// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package authn verifies signed JSON Web Tokens (JWTs) from trusted issuers:
// Kubernetes service-account tokens for agents and identity-provider tokens
// for the end users that agents act for.
//
// Signature checks use go-jose (the JOSE library Kubernetes uses). Only
// asymmetric algorithms are accepted, so "none" and HMAC key-confusion
// attacks fail at parse time.
package authn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"agentgw/internal/config"
)

// Errors returned by Verify.
var (
	ErrMissingToken    = errors.New("missing token")
	ErrInvalidToken    = errors.New("invalid token")
	ErrUntrustedIssuer = errors.New("token issuer is not trusted")
	ErrUnavailable     = errors.New("identity provider unavailable")
)

const (
	// Leeway is the clock skew tolerated for exp, nbf and iat.
	Leeway = 60 * time.Second
	// MaxTokenBytes bounds the size of a token we are willing to parse.
	MaxTokenBytes = 16 << 10
	// RefreshInterval is how long fetched keys are used before refreshing.
	RefreshInterval = time.Hour
	// MinRefetchInterval rate-limits key fetches per issuer, including
	// fetches triggered by tokens that name unknown keys.
	MinRefetchInterval = 30 * time.Second

	maxDocumentBytes = 1 << 20
	fetchTimeout     = 10 * time.Second
)

// Identity is the verified subject of a token.
type Identity struct {
	Issuer  string
	Subject string
	Claims  map[string]any
}

// Claim returns a string claim. "sub" is the subject; other claims must be
// strings, or "" is returned.
func (id Identity) Claim(name string) string {
	if name == "sub" {
		return id.Subject
	}
	v, _ := id.Claims[name].(string)
	return v
}

// asymmetric lists the accepted algorithms; config.SigningAlgorithms is
// the single source of truth.
var asymmetric = func() []jose.SignatureAlgorithm {
	out := make([]jose.SignatureAlgorithm, len(config.SigningAlgorithms))
	for i, name := range config.SigningAlgorithms {
		out[i] = jose.SignatureAlgorithm(name)
	}
	return out
}()

// Verifier validates JWTs from a fixed set of trusted issuers. Signing keys
// are fetched lazily (from jwks_url, or by OIDC discovery), cached for
// RefreshInterval, and refetched at most once per MinRefetchInterval when
// a token names an unknown key. If a refresh fails, cached keys stay in use.
type Verifier struct {
	issuers map[string]*issuer
	client  *http.Client
	now     func() time.Time
}

type issuer struct {
	cfg       config.JWTIssuer
	algs      []jose.SignatureAlgorithm
	mu        sync.Mutex
	jwksURL   string
	keys      []jose.JSONWebKey
	fetchedAt time.Time
	triedAt   time.Time
}

// New creates a verifier for the given issuers. A nil client uses a
// default client with a timeout.
func New(issuers []config.JWTIssuer, client *http.Client) *Verifier {
	if client == nil {
		client = &http.Client{Timeout: fetchTimeout}
	}
	v := &Verifier{issuers: map[string]*issuer{}, client: client, now: time.Now}
	for _, is := range issuers {
		algs := asymmetric
		if len(is.Algorithms) > 0 {
			algs = nil
			for _, name := range is.Algorithms {
				if slices.Contains(config.SigningAlgorithms, name) {
					algs = append(algs, jose.SignatureAlgorithm(name))
				}
			}
		}
		v.issuers[is.Issuer] = &issuer{cfg: is, algs: algs, jwksURL: is.JWKSURL}
	}
	return v
}

func setClock(v *Verifier, t time.Time) { v.now = func() time.Time { return t } }

// Verify checks a raw JWT and returns its identity.
func (v *Verifier) Verify(ctx context.Context, raw string) (Identity, error) {
	if raw == "" {
		return Identity{}, ErrMissingToken
	}
	if len(raw) > MaxTokenBytes {
		return Identity{}, fmt.Errorf("%w: larger than %d bytes", ErrInvalidToken, MaxTokenBytes)
	}
	tok, err := jwt.ParseSigned(raw, asymmetric)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	// The issuer claim only selects which keys to try; it is checked again
	// after the signature is verified.
	var unverified jwt.Claims
	if err := tok.UnsafeClaimsWithoutVerification(&unverified); err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	is, ok := v.issuers[unverified.Issuer]
	if !ok {
		return Identity{}, ErrUntrustedIssuer
	}
	h := tok.Headers[0]
	if !slices.Contains(is.algs, jose.SignatureAlgorithm(h.Algorithm)) {
		return Identity{}, fmt.Errorf("%w: algorithm %s not allowed", ErrInvalidToken, h.Algorithm)
	}
	keys, err := is.keySet(ctx, v, false)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	id, matched, err := is.verify(tok, keys, v.now())
	if !matched && h.KeyID != "" {
		// The issuer may have rotated its keys since we fetched them.
		if keys, ferr := is.keySet(ctx, v, true); ferr == nil {
			id, _, err = is.verify(tok, keys, v.now())
		}
	}
	return id, err
}

// Ready reports whether signing keys can be obtained for every issuer.
func (v *Verifier) Ready(ctx context.Context) error {
	for name, is := range v.issuers {
		if _, err := is.keySet(ctx, v, false); err != nil {
			return fmt.Errorf("issuer %s: %w", name, err)
		}
	}
	return nil
}

// verify checks tok against keys. matched reports whether any key was a
// candidate (same key ID, signing use and algorithm).
func (is *issuer) verify(tok *jwt.JSONWebToken, keys []jose.JSONWebKey, now time.Time) (Identity, bool, error) {
	h := tok.Headers[0]
	matched := false
	for _, k := range keys {
		if (h.KeyID != "" && k.KeyID != h.KeyID) || (k.Use != "" && k.Use != "sig") ||
			(k.Algorithm != "" && k.Algorithm != h.Algorithm) {
			continue
		}
		matched = true
		var claims jwt.Claims
		extra := map[string]any{}
		if tok.Claims(k.Key, &claims, &extra) != nil {
			continue
		}
		if claims.Expiry == nil {
			return Identity{}, true, fmt.Errorf("%w: exp claim is required", ErrInvalidToken)
		}
		expected := jwt.Expected{Issuer: is.cfg.Issuer, Time: now}
		if is.cfg.AudienceClaim != "client_id" {
			expected.AnyAudience = is.cfg.Audiences
		}
		if err := claims.ValidateWithLeeway(expected, Leeway); err != nil {
			return Identity{}, true, fmt.Errorf("%w: %w", ErrInvalidToken, err)
		}
		if is.cfg.AudienceClaim == "client_id" {
			if client, _ := extra["client_id"].(string); !slices.Contains(is.cfg.Audiences, client) {
				return Identity{}, true, fmt.Errorf("%w: client_id is not accepted", ErrInvalidToken)
			}
		}
		granted := tokenScopes(extra)
		for _, want := range is.cfg.RequiredScopes {
			if !granted[want] {
				return Identity{}, true, fmt.Errorf("%w: missing scope %q", ErrInvalidToken, want)
			}
		}
		return Identity{Issuer: claims.Issuer, Subject: claims.Subject, Claims: extra}, true, nil
	}
	return Identity{}, matched, fmt.Errorf("%w: signature not valid for any published key", ErrInvalidToken)
}

// tokenScopes collects granted scopes from "scope" (space-separated, as
// OAuth 2.0 and Amazon Cognito use) and "scp" (Microsoft Entra ID).
func tokenScopes(claims map[string]any) map[string]bool {
	out := map[string]bool{}
	for _, name := range []string{"scope", "scp"} {
		switch v := claims[name].(type) {
		case string:
			for _, sc := range strings.Fields(v) {
				out[sc] = true
			}
		case []any:
			for _, x := range v {
				if sc, ok := x.(string); ok {
					out[sc] = true
				}
			}
		}
	}
	return out
}

// keySet returns the issuer's cached keys, fetching them when missing,
// stale or (with force) possibly rotated, but never more often than
// MinRefetchInterval.
func (is *issuer) keySet(ctx context.Context, v *Verifier, force bool) ([]jose.JSONWebKey, error) {
	is.mu.Lock()
	defer is.mu.Unlock()
	now := v.now()
	stale := is.keys == nil || force || now.Sub(is.fetchedAt) >= RefreshInterval
	mayFetch := is.triedAt.IsZero() || now.Sub(is.triedAt) >= MinRefetchInterval
	if stale && mayFetch {
		is.triedAt = now
		keys, err := v.fetchKeys(ctx, is)
		if err == nil {
			is.keys, is.fetchedAt = keys, now
		} else if is.keys == nil {
			return nil, err
		}
		// A failed refresh keeps the cached keys in use.
	}
	if is.keys == nil {
		return nil, errors.New("signing keys unavailable; will retry")
	}
	return is.keys, nil
}

// fetchKeys resolves the key set URL (by OIDC discovery if needed) and
// returns the usable public signing keys. Called with is.mu held.
func (v *Verifier) fetchKeys(ctx context.Context, is *issuer) ([]jose.JSONWebKey, error) {
	if is.jwksURL == "" {
		var doc struct {
			Issuer  string `json:"issuer"`
			JWKSURI string `json:"jwks_uri"`
		}
		wellKnown := strings.TrimSuffix(is.cfg.Issuer, "/") + "/.well-known/openid-configuration"
		if err := v.getJSON(ctx, wellKnown, &doc); err != nil {
			return nil, fmt.Errorf("discovery: %w", err)
		}
		if doc.Issuer != is.cfg.Issuer {
			return nil, fmt.Errorf("discovery document is for issuer %q", doc.Issuer)
		}
		if doc.JWKSURI == "" {
			return nil, errors.New("discovery document has no jwks_uri")
		}
		is.jwksURL = doc.JWKSURI
	}
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := v.getJSON(ctx, is.jwksURL, &set); err != nil {
		return nil, fmt.Errorf("fetch keys: %w", err)
	}
	var keys []jose.JSONWebKey
	for _, raw := range set.Keys {
		var k jose.JSONWebKey
		if k.UnmarshalJSON(raw) != nil {
			continue // a key type we cannot use must not break the others
		}
		if pub := k.Public(); pub.Valid() {
			keys = append(keys, pub) // symmetric keys have no public form
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("key set has no usable signing keys")
	}
	return keys, nil
}

func (v *Verifier) getJSON(ctx context.Context, url string, dst any) error {
	// A client hanging up must not abort a shared fetch.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := v.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxDocumentBytes)).Decode(dst)
}
