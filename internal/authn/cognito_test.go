// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package authn

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"agentgw/internal/authn/authntest"
	"agentgw/internal/config"
)

// Amazon Cognito machine-to-machine access tokens carry no "aud" claim.
// They name the app client in "client_id" and grant "scope".
var acceptedClients = []string{"orchestrator-client", "text2sql-client"}

const requiredScope = "agents/invoke"

func cognitoEnv(t testing.TB) *env {
	key := authntest.NewRSAKey(t, "cognito-1")
	p := authntest.NewIDP(t, key)
	v := New([]config.JWTIssuer{{
		Issuer: p.Issuer, JWKSURL: p.JWKSURL(), AudienceClaim: "client_id",
		Audiences: acceptedClients, RequiredScopes: []string{requiredScope},
	}}, p.Server.Client())
	setClock(v, fixedNow)
	return &env{t: t, idp: p, v: v, trusted: []authntest.Key{key}}
}

func genScopes(t *rapid.T, withRequired bool) []string {
	scopes := rapid.SliceOfN(rapid.StringMatching(`[a-z]{2,8}/[a-z]{2,8}`).
		Filter(func(s string) bool { return s != requiredScope }), 0, 4).Draw(t, "otherScopes")
	if withRequired {
		scopes = append(scopes, requiredScope)
	}
	return rapid.Permutation(scopes).Draw(t, "scopes")
}

func cognitoClaims(t *rapid.T, iss, clientID string, scopes []string) map[string]any {
	m := map[string]any{
		"iss": iss, "sub": clientID, "client_id": clientID, "token_use": "access",
		"exp": fixedNow.Add(time.Duration(rapid.IntRange(60, 3600).Draw(t, "ttl")) * time.Second).Unix(),
		"iat": fixedNow.Unix(),
	}
	// Cognito uses a space-separated "scope"; Entra ID uses "scp".
	if rapid.Bool().Draw(t, "scpArray") {
		m["scp"] = scopes
	} else {
		m["scope"] = strings.Join(scopes, " ")
	}
	return m
}

// Property: an accepted client with the required scope verifies, whatever
// other scopes it holds and however they are encoded.
func TestPropertyCognitoAccessTokensVerify(t *testing.T) {
	e := cognitoEnv(t)
	rapid.Check(t, func(t *rapid.T) {
		client := rapid.SampledFrom(acceptedClients).Draw(t, "client")
		tok := sign(e.trusted[0], nil, cognitoClaims(t, e.idp.Issuer, client, genScopes(t, true)))
		id, err := e.v.Verify(context.Background(), tok)
		if err != nil || id.Subject != client {
			t.Fatalf("accepted client rejected: %+v %v", id, err)
		}
	})
}

// Property: an unknown client, or a token without the required scope, is
// rejected.
func TestPropertyCognitoTokensWithoutClientOrScopeFail(t *testing.T) {
	e := cognitoEnv(t)
	rapid.Check(t, func(t *rapid.T) {
		client := rapid.SampledFrom(acceptedClients).Draw(t, "client")
		withScope := true
		switch rapid.SampledFrom([]string{"unknown-client", "missing-scope"}).Draw(t, "defect") {
		case "unknown-client":
			client = rapid.StringMatching(`[a-z0-9]{8,26}`).Filter(func(s string) bool {
				return s != acceptedClients[0] && s != acceptedClients[1]
			}).Draw(t, "unknownClient")
		case "missing-scope":
			withScope = false
		}
		tok := sign(e.trusted[0], nil, cognitoClaims(t, e.idp.Issuer, client, genScopes(t, withScope)))
		if _, err := e.v.Verify(context.Background(), tok); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("err = %v, want ErrInvalidToken", err)
		}
	})
}
