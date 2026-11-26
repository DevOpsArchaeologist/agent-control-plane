// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package authn

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"agentgw/internal/authn/authntest"
	"agentgw/internal/config"
)

var fixedNow = time.Unix(1_800_000_000, 0)

const audience = "agentgw"

var (
	sign      = authntest.Sign
	b64       = authntest.B64
	newRSAKey = authntest.NewRSAKey
)

// env is a verifier that trusts one fake IdP, with a fixed clock.
type env struct {
	t         testing.TB
	idp       *authntest.IDP
	v         *Verifier
	trusted   []authntest.Key
	untrusted []authntest.Key
	jwksURL   bool
}

func newEnv(t testing.TB, jwksURL bool) *env {
	t.Helper()
	trusted := []authntest.Key{authntest.NewRSAKey(t, "rsa-1"), authntest.NewECKey(t, "ec-1")}
	// Untrusted keys reuse trusted key IDs to model impersonation.
	untrusted := []authntest.Key{authntest.NewRSAKey(t, "rsa-1"), authntest.NewECKey(t, "ec-1")}
	return buildEnv(t, trusted, untrusted, jwksURL)
}

// fresh returns a new IdP and verifier with the same keys, for property
// tests that need clean counters in every generated case.
func (e *env) fresh() *env { return buildEnv(e.t, e.trusted, e.untrusted, e.jwksURL) }

func buildEnv(t testing.TB, trusted, untrusted []authntest.Key, jwksURL bool) *env {
	p := authntest.NewIDP(t, trusted...)
	iss := config.JWTIssuer{Issuer: p.Issuer, Audiences: []string{audience}}
	if jwksURL {
		iss.JWKSURL = p.JWKSURL()
	}
	v := New([]config.JWTIssuer{iss}, p.Server.Client())
	setClock(v, fixedNow)
	return &env{t: t, idp: p, v: v, trusted: trusted, untrusted: untrusted, jwksURL: jwksURL}
}

type claimSet struct {
	sub string
	m   map[string]any
}

// genClaims draws a valid claim set for issuer iss at fixedNow.
func genClaims(t *rapid.T, iss string) claimSet {
	sub := rapid.StringMatching(`[A-Za-z0-9:._@-]{1,64}`).Draw(t, "sub")
	auds := rapid.SliceOfN(rapid.StringMatching(`[a-z]{1,10}`), 0, 3).Draw(t, "otherAudiences")
	auds = rapid.Permutation(append(auds, audience)).Draw(t, "audiences")
	var aud any = auds
	if len(auds) == 1 && rapid.Bool().Draw(t, "audienceAsString") {
		aud = auds[0]
	}
	ttl := time.Duration(rapid.IntRange(1, 86_400).Draw(t, "ttlSeconds")) * time.Second
	age := time.Duration(rapid.IntRange(0, 3_600).Draw(t, "ageSeconds")) * time.Second
	m := map[string]any{
		"iss": iss, "sub": sub, "aud": aud,
		"exp": fixedNow.Add(ttl).Unix(),
		"iat": fixedNow.Add(-age).Unix(),
	}
	if rapid.Bool().Draw(t, "withNotBefore") {
		m["nbf"] = fixedNow.Add(-age).Unix()
	}
	if rapid.Bool().Draw(t, "withGroups") {
		m["groups"] = rapid.SliceOfN(rapid.StringMatching(`[a-z-]{1,12}`), 1, 4).Draw(t, "groups")
	}
	return claimSet{sub: sub, m: m}
}

// sameDecoded reports whether two compact tokens decode to identical
// bytes. Base64url's unused trailing bits make some edits invisible
// after decoding; such edits do not change what was signed.
func sameDecoded(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	if len(pa) != 3 || len(pb) != 3 {
		return false
	}
	for i := range pa {
		da, errA := base64.RawURLEncoding.DecodeString(pa[i])
		db, errB := base64.RawURLEncoding.DecodeString(pb[i])
		if errA != nil || errB != nil || string(da) != string(db) {
			return false
		}
	}
	return true
}
