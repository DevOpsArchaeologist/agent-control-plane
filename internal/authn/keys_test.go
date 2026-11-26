// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package authn

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"pgregory.net/rapid"

	"agentgw/internal/config"
)

func validClaims(iss string) map[string]any {
	return map[string]any{"iss": iss, "sub": "system:serviceaccount:agents:support", "aud": audience,
		"exp": fixedNow.Unix() + 600}
}

func TestDiscoveryFindsKeys(t *testing.T) {
	e := newEnv(t, false) // no jwks_url: must use OIDC discovery
	if _, err := e.v.Verify(context.Background(), sign(e.trusted[0], nil, validClaims(e.idp.Issuer))); err != nil {
		t.Fatalf("verify via discovery: %v", err)
	}
	if e.idp.DiscoveryHits.Load() != 1 {
		t.Fatalf("discovery hits = %d, want 1", e.idp.DiscoveryHits.Load())
	}
}

func TestDiscoveryRejectsIssuerMismatch(t *testing.T) {
	key := newRSAKey(t, "k")
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": "https://someone-else.example", "jwks_uri": "https://someone-else.example/keys"})
	}))
	t.Cleanup(evil.Close)
	v := New([]config.JWTIssuer{{Issuer: evil.URL, Audiences: []string{audience}}}, evil.Client())
	setClock(v, fixedNow)
	if _, err := v.Verify(context.Background(), sign(key, nil, validClaims(evil.URL))); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

// Property: keys are cached, so any number of verifications within the
// refresh interval fetches the key set once.
func TestPropertyKeysAreCached(t *testing.T) {
	base := newEnv(t, true)
	rapid.Check(t, func(t *rapid.T) {
		e := base.fresh()
		n := rapid.IntRange(1, 25).Draw(t, "verifications")
		for i := 0; i < n; i++ {
			key := rapid.SampledFrom(e.trusted).Draw(t, "key")
			if _, err := e.v.Verify(context.Background(), sign(key, nil, validClaims(e.idp.Issuer))); err != nil {
				t.Fatalf("verify %d: %v", i, err)
			}
		}
		if hits := e.idp.JWKSHits.Load(); hits != 1 {
			t.Fatalf("%d verifications fetched keys %d times, want 1", n, hits)
		}
	})
}

// Property: tokens naming unknown key IDs trigger at most one refetch per
// MinRefetchInterval, so attackers cannot use the gateway to flood the
// identity provider.
func TestPropertyUnknownKeyRefetchIsRateLimited(t *testing.T) {
	base := newEnv(t, true)
	rapid.Check(t, func(t *rapid.T) {
		e := base.fresh()
		n := rapid.IntRange(1, 25).Draw(t, "attempts")
		for i := 0; i < n; i++ {
			kid := rapid.StringMatching(`[a-z0-9]{1,12}`).Draw(t, "kid")
			forged := sign(e.untrusted[0], map[string]any{"kid": kid}, validClaims(e.idp.Issuer))
			_, _ = e.v.Verify(context.Background(), forged)
		}
		if hits := e.idp.JWKSHits.Load(); hits > 2 {
			t.Fatalf("%d unknown-kid tokens caused %d key fetches, want at most 2", n, hits)
		}
	})
}

func TestKeyRotationIsPickedUp(t *testing.T) {
	e := newEnv(t, true)
	ctx := context.Background()
	if _, err := e.v.Verify(ctx, sign(e.trusted[0], nil, validClaims(e.idp.Issuer))); err != nil {
		t.Fatal(err)
	}
	rotated := newRSAKey(t, "rsa-2")
	e.idp.Publish(append(e.trusted, rotated)...)
	setClock(e.v, fixedNow.Add(MinRefetchInterval))
	if _, err := e.v.Verify(ctx, sign(rotated, nil, validClaims(e.idp.Issuer))); err != nil {
		t.Fatalf("token signed with rotated key rejected: %v", err)
	}
}

func TestCachedKeysSurviveOutage(t *testing.T) {
	e := newEnv(t, true)
	ctx := context.Background()
	tok := sign(e.trusted[1], nil, validClaims(e.idp.Issuer))
	if _, err := e.v.Verify(ctx, tok); err != nil {
		t.Fatal(err)
	}
	e.idp.Down.Store(true)
	setClock(e.v, fixedNow.Add(RefreshInterval+MinRefetchInterval)) // keys are stale; refresh fails
	claims := validClaims(e.idp.Issuer)
	claims["exp"] = fixedNow.Add(2 * RefreshInterval).Unix()
	if _, err := e.v.Verify(ctx, sign(e.trusted[1], nil, claims)); err != nil {
		t.Fatalf("cached keys not used during outage: %v", err)
	}
}

func TestReadyReportsOutage(t *testing.T) {
	e := newEnv(t, true)
	e.idp.Down.Store(true)
	if err := e.v.Ready(context.Background()); err == nil {
		t.Fatal("Ready must fail when no keys can be fetched")
	}
	_, err := e.v.Verify(context.Background(), sign(e.trusted[0], nil, validClaims(e.idp.Issuer)))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	e.idp.Down.Store(false)
	setClock(e.v, fixedNow.Add(MinRefetchInterval))
	if err := e.v.Ready(context.Background()); err != nil {
		t.Fatalf("Ready after recovery: %v", err)
	}
}
