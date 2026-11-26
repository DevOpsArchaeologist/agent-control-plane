// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package authntest provides a fake OpenID Connect provider and a JWT
// signer for tests. Tokens are signed with the standard library only, so
// tests do not depend on the JOSE library under test.
package authntest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// Key is a signing key with a key ID and JWS algorithm.
type Key struct {
	KID    string
	Alg    string
	Signer crypto.Signer
}

// NewRSAKey returns an RS256 key.
func NewRSAKey(t testing.TB, kid string) Key {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return Key{KID: kid, Alg: "RS256", Signer: k}
}

// NewECKey returns an ES256 key.
func NewECKey(t testing.TB, kid string) Key {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return Key{KID: kid, Alg: "ES256", Signer: k}
}

// B64 is unpadded base64url, as used by JWS.
func B64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func pad32(n *big.Int) []byte {
	out := make([]byte, 32)
	n.FillBytes(out)
	return out
}

// JWK returns the public key in JSON Web Key form.
func (k Key) JWK() map[string]any {
	switch p := k.Signer.Public().(type) {
	case *rsa.PublicKey:
		return map[string]any{"kty": "RSA", "kid": k.KID, "use": "sig", "alg": k.Alg,
			"n": B64(p.N.Bytes()), "e": B64(big.NewInt(int64(p.E)).Bytes())}
	case *ecdsa.PublicKey:
		point, err := p.Bytes() // uncompressed: 0x04 || X || Y
		if err != nil {
			panic(err)
		}
		return map[string]any{"kty": "EC", "kid": k.KID, "use": "sig", "alg": k.Alg, "crv": "P-256",
			"x": B64(point[1:33]), "y": B64(point[33:65])}
	}
	panic("authntest: unsupported key type")
}

// Sign produces a compact JWS. header entries override the defaults
// (alg, typ, kid); a nil value removes an entry.
func Sign(k Key, header, claims map[string]any) string {
	h := map[string]any{"alg": k.Alg, "typ": "JWT", "kid": k.KID}
	for name, v := range header {
		if v == nil {
			delete(h, name)
		} else {
			h[name] = v
		}
	}
	hb, _ := json.Marshal(h)
	cb, _ := json.Marshal(claims)
	input := B64(hb) + "." + B64(cb)
	sum := sha256.Sum256([]byte(input))
	var sig []byte
	switch p := k.Signer.(type) {
	case *rsa.PrivateKey:
		s, err := rsa.SignPKCS1v15(rand.Reader, p, crypto.SHA256, sum[:])
		if err != nil {
			panic(err)
		}
		sig = s
	case *ecdsa.PrivateKey:
		r, s, err := ecdsa.Sign(rand.Reader, p, sum[:])
		if err != nil {
			panic(err)
		}
		sig = append(pad32(r), pad32(s)...)
	}
	return input + "." + B64(sig)
}

// IDP is a fake OpenID Connect provider serving discovery and a JWKS.
type IDP struct {
	Server        *httptest.Server
	Issuer        string
	JWKSHits      atomic.Int32
	DiscoveryHits atomic.Int32
	// Down makes every endpoint return 503.
	Down atomic.Bool

	mu        sync.Mutex
	published []Key
}

// NewIDP starts a provider that publishes keys. Its issuer is its URL.
func NewIDP(t testing.TB, keys ...Key) *IDP {
	t.Helper()
	p := &IDP{published: keys}
	p.Server = httptest.NewServer(http.HandlerFunc(p.serve))
	p.Issuer = p.Server.URL
	t.Cleanup(p.Server.Close)
	return p
}

// JWKSURL is the provider's key set endpoint.
func (p *IDP) JWKSURL() string { return p.Issuer + "/keys" }

// Publish replaces the published keys.
func (p *IDP) Publish(keys ...Key) {
	p.mu.Lock()
	p.published = keys
	p.mu.Unlock()
}

func (p *IDP) serve(w http.ResponseWriter, r *http.Request) {
	if p.Down.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		p.DiscoveryHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": p.Issuer, "jwks_uri": p.JWKSURL()})
	case "/keys":
		p.JWKSHits.Add(1)
		p.mu.Lock()
		set := []any{}
		for _, k := range p.published {
			set = append(set, k.JWK())
		}
		p.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": set})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}
