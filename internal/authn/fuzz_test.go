// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package authn

import (
	"context"
	"testing"
)

// FuzzVerify checks that no input panics the verifier and that anything
// it accepts was issued by the trusted issuer.
func FuzzVerify(f *testing.F) {
	e := newEnv(f, true)
	f.Add(sign(e.trusted[0], nil, validClaims(e.idp.Issuer)))
	f.Add(sign(e.trusted[1], map[string]any{"kid": nil}, validClaims(e.idp.Issuer)))
	f.Add("")
	f.Add("a.b.c")
	f.Add("eyJhbGciOiJub25lIn0.e30.")
	f.Fuzz(func(t *testing.T, s string) {
		id, err := e.v.Verify(context.Background(), s)
		if err == nil && id.Issuer != e.idp.Issuer {
			t.Fatalf("accepted token from issuer %q", id.Issuer)
		}
	})
}
