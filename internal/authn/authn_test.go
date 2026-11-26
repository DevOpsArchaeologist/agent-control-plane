// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package authn

import (
	"context"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

const b64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_."

// Property: changing any single character of a valid token never yields
// a token that verifies with different content.
func TestPropertyTamperedTokensFail(t *testing.T) {
	e := newEnv(t, true)
	rapid.Check(t, func(t *rapid.T) {
		key := rapid.SampledFrom(e.trusted).Draw(t, "key")
		tok := sign(key, nil, genClaims(t, e.idp.Issuer).m)
		i := rapid.IntRange(0, len(tok)-1).Draw(t, "position")
		c := rapid.SampledFrom([]byte(b64Alphabet)).
			Filter(func(b byte) bool { return b != tok[i] }).Draw(t, "replacement")
		mutated := tok[:i] + string(c) + tok[i+1:]
		if _, err := e.v.Verify(context.Background(), mutated); err == nil && !sameDecoded(tok, mutated) {
			t.Fatalf("tampered token verified (position %d)", i)
		}
	})
}

// Property: a token signed by a key the issuer never published does not
// verify, even when it claims a trusted key ID.
func TestPropertyUntrustedKeysFail(t *testing.T) {
	e := newEnv(t, true)
	rapid.Check(t, func(t *rapid.T) {
		key := rapid.SampledFrom(e.untrusted).Draw(t, "key")
		tok := sign(key, nil, genClaims(t, e.idp.Issuer).m)
		if _, err := e.v.Verify(context.Background(), tok); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("token from untrusted key: err = %v, want ErrInvalidToken", err)
		}
	})
}

// Property: arbitrary input never verifies and never panics.
func TestPropertyGarbageFails(t *testing.T) {
	e := newEnv(t, true)
	rapid.Check(t, func(t *rapid.T) {
		s := rapid.OneOf(
			rapid.String(),
			rapid.StringMatching(`[A-Za-z0-9_-]{0,40}\.[A-Za-z0-9_-]{0,40}\.[A-Za-z0-9_-]{0,40}`),
		).Draw(t, "input")
		if _, err := e.v.Verify(context.Background(), s); err == nil {
			t.Fatalf("garbage verified: %q", s)
		}
	})
}

// Property: a correctly signed token outside its validity window, issued
// for another audience, or without an expiry, is rejected.
func TestPropertyInvalidClaimsFail(t *testing.T) {
	e := newEnv(t, true)
	beyondLeeway := func(t *rapid.T, label string) int64 {
		return int64(rapid.IntRange(int(Leeway.Seconds())+1, 30*86_400).Draw(t, label))
	}
	rapid.Check(t, func(t *rapid.T) {
		key := rapid.SampledFrom(e.trusted).Draw(t, "key")
		c := genClaims(t, e.idp.Issuer)
		now := fixedNow.Unix()
		switch rapid.SampledFrom([]string{"expired", "not-yet-valid", "issued-in-future", "wrong-audience", "no-expiry"}).Draw(t, "defect") {
		case "expired":
			c.m["exp"] = now - beyondLeeway(t, "expiredBy")
		case "not-yet-valid":
			c.m["nbf"] = now + beyondLeeway(t, "validIn")
		case "issued-in-future":
			c.m["iat"] = now + beyondLeeway(t, "issuedIn")
		case "wrong-audience":
			c.m["aud"] = rapid.SliceOfN(rapid.StringMatching(`[a-z]{1,10}`).
				Filter(func(s string) bool { return s != audience }), 1, 3).Draw(t, "audiences")
		case "no-expiry":
			delete(c.m, "exp")
		}
		if _, err := e.v.Verify(context.Background(), sign(key, nil, c.m)); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("err = %v, want ErrInvalidToken", err)
		}
	})
}

// Property: tokens naming an issuer we do not trust are rejected as such.
func TestPropertyUntrustedIssuerFails(t *testing.T) {
	e := newEnv(t, true)
	rapid.Check(t, func(t *rapid.T) {
		c := genClaims(t, e.idp.Issuer)
		c.m["iss"] = rapid.StringMatching(`https://[a-z]{1,12}\.example/[a-z]{0,8}`).Draw(t, "issuer")
		if _, err := e.v.Verify(context.Background(), sign(e.trusted[0], nil, c.m)); !errors.Is(err, ErrUntrustedIssuer) {
			t.Fatalf("err = %v, want ErrUntrustedIssuer", err)
		}
	})
}

func TestOversizedTokenRejectedWithoutParsing(t *testing.T) {
	e := newEnv(t, true)
	huge := map[string]any{"iss": e.idp.Issuer, "sub": "x", "aud": audience,
		"exp": fixedNow.Unix() + 600, "pad": strings.Repeat("a", MaxTokenBytes)}
	if _, err := e.v.Verify(context.Background(), sign(e.trusted[0], nil, huge)); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("err = %v, want ErrInvalidToken", err)
	}
	if hits := e.idp.JWKSHits.Load(); hits != 0 {
		t.Fatalf("oversized token caused %d key fetches", hits)
	}
}

// Known JWT attacks. These are specific crafted inputs, so they are
// example-based.
func TestKnownAttacksFail(t *testing.T) {
	e := newEnv(t, true)
	claims := map[string]any{"iss": e.idp.Issuer, "sub": "mallory", "aud": audience,
		"exp": fixedNow.Unix() + 600}
	rsaKey := e.trusted[0]
	valid := sign(rsaKey, nil, claims)
	parts := strings.Split(valid, ".")

	// alg=none with an empty signature.
	noneHeader, _ := json.Marshal(map[string]any{"alg": "none", "typ": "JWT"})
	none := b64(noneHeader) + "." + parts[1] + "."

	// HS256 signed with the issuer's public key as the HMAC secret: the
	// classic algorithm-confusion attack.
	pub, _ := x509.MarshalPKIXPublicKey(rsaKey.Signer.Public().(*rsa.PublicKey))
	hsHeader, _ := json.Marshal(map[string]any{"alg": "HS256", "typ": "JWT", "kid": rsaKey.KID})
	input := b64(hsHeader) + "." + parts[1]
	mac := hmac.New(sha256.New, pub)
	mac.Write([]byte(input))
	confused := input + "." + b64(mac.Sum(nil))

	cases := map[string]string{
		"alg none":          none,
		"hs256 confusion":   confused,
		"signature removed": parts[0] + "." + parts[1] + ".",
		"two segments":      parts[0] + "." + parts[1],
		"unknown kid":       sign(newRSAKey(t, "rogue"), nil, claims),
	}
	for name, tok := range cases {
		if _, err := e.v.Verify(context.Background(), tok); err == nil {
			t.Errorf("%s: token verified", name)
		}
	}
	if _, err := e.v.Verify(context.Background(), valid); err != nil {
		t.Fatalf("control token rejected: %v", err)
	}
}

// Property: any well-formed token, signed by a trusted key, issued by a
// trusted issuer for our audience and currently valid, verifies and
// yields its subject and issuer.
func TestPropertyValidTokensVerify(t *testing.T) {
	e := newEnv(t, true)
	rapid.Check(t, func(t *rapid.T) {
		key := rapid.SampledFrom(e.trusted).Draw(t, "key")
		c := genClaims(t, e.idp.Issuer)
		id, err := e.v.Verify(context.Background(), sign(key, nil, c.m))
		if err != nil {
			t.Fatalf("valid token rejected: %v", err)
		}
		if id.Subject != c.sub || id.Issuer != e.idp.Issuer {
			t.Fatalf("identity = %+v, want subject %q issuer %q", id, c.sub, e.idp.Issuer)
		}
	})
}
