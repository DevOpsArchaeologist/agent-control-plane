// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agentgw/internal/awsauth"
)

// fakeSignedBedrock checks SigV4 the way AWS does: it signs the request it
// received again with the same key and time, and compares. That catches a
// path, body or header that changed after signing.
func fakeSignedBedrock(t *testing.T, secret string) (*httptest.Server, *sync.Map) {
	t.Helper()
	seen := &sync.Map{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got := r.Header.Get("Authorization")
		seen.Store("authorization", got)
		seen.Store("path", r.URL.EscapedPath())
		when, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
		if err != nil || !strings.HasPrefix(got, "AWS4-HMAC-SHA256 Credential=AKIDTEST/") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"missing or malformed signature"}`)
			return
		}
		check, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
		for _, k := range []string{"Content-Type", "X-Amz-Security-Token"} {
			if v := r.Header.Get(k); v != "" {
				check.Header.Set(k, v)
			}
		}
		awsauth.Sign(check, body, awsauth.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: secret,
			SessionToken: r.Header.Get("X-Amz-Security-Token")}, "us-east-1", "bedrock", when)
		if check.Header.Get("Authorization") != got {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"The request signature we calculated does not match the signature you provided."}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output":{"message":{"role":"assistant","content":[{"text":"signed ok"}]}},"stopReason":"end_turn",
			"usage":{"inputTokens":10,"outputTokens":2,"totalTokens":12}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, seen
}

func sigv4YAML(url string) string {
	return providerAgents + fmt.Sprintf(`
models:
  - name: llama
    upstream_model: "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.meta.llama4-maverick"
    api: bedrock
    aws_auth: sigv4
    aws_region: us-east-1
    backends: ["%s"]
    external: true
`, url)
}

func clearAWSEnv(t *testing.T) {
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_ROLE_ARN",
		"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"} {
		t.Setenv(k, "")
	}
}

func TestBedrockSigV4EndToEnd(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
	t.Setenv("AWS_SESSION_TOKEN", "test-session")
	srv, seen := fakeSignedBedrock(t, "test-secret")
	h := newHarness(t, sigv4YAML(srv.URL))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "sig-1", map[string]any{
		"model": "llama", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "signed ok") {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	if p, _ := seen.Load("path"); p != "/model/arn:aws:bedrock:us-east-1:123456789012:inference-profile%2Fus.meta.llama4-maverick/converse" {
		t.Fatalf("path on the wire: %v", p)
	}
	if a, _ := seen.Load("authorization"); !strings.Contains(a.(string), "SignedHeaders=content-type;host;x-amz-date;x-amz-security-token,") {
		t.Fatalf("authorization: %v", a)
	}
}

func TestBedrockSigV4WrongSecretIsRejected(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "not-the-secret")
	srv, _ := fakeSignedBedrock(t, "test-secret")
	h := newHarness(t, sigv4YAML(srv.URL))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "sig-2", map[string]any{
		"model": "llama", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), "signature") {
		t.Fatalf("the stand-in must reject a wrong key, or it checks nothing: %d %s", resp.StatusCode, b)
	}
}

func TestBedrockSigV4NoCredentials(t *testing.T) {
	clearAWSEnv(t)
	srv, _ := fakeSignedBedrock(t, "test-secret")
	h := newHarness(t, sigv4YAML(srv.URL))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "sig-3", map[string]any{
		"model": "llama", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if resp.StatusCode != http.StatusServiceUnavailable || errType(b) != "credentials_unavailable" {
		t.Fatalf("want 503 credentials_unavailable, got %d %s", resp.StatusCode, b)
	}
}
