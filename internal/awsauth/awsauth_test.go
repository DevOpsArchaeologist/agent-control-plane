// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package awsauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The AWS Signature Version 4 test suite, as published with botocore
// (github.com/boto/botocore, tests/unit/auth/aws4_testsuite, Apache-2.0).
var suiteCreds = Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}

var suiteTime = time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)

func TestSignAWSTestSuite(t *testing.T) {
	cases := []struct {
		name, method, target, contentType, body, signedHeaders, signature string
	}{
		{"get-vanilla", "GET", "/", "", "", "host;x-amz-date", "5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"},
		{"post-vanilla", "POST", "/", "", "", "host;x-amz-date", "5da7c1a2acd57cee7505fc6676e4e544621c30862966e37dddb68e92efbe5d6b"},
		{"get-vanilla-query-order-key-case", "GET", "/?Param2=value2&Param1=value1", "", "", "host;x-amz-date", "b97d918cfa904a5beff61c982a1b6f458b799221646efd99d3219ec94cdf2500"},
		{"post-x-www-form-urlencoded", "POST", "/", "application/x-www-form-urlencoded", "Param1=value1", "content-type;host;x-amz-date", "ff11897932ad3f4e8b18135d722051e5ac45fc38421b1da7b9d196a0fe09473a"},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(c.method, "https://example.amazonaws.com"+c.target, strings.NewReader(c.body))
		if c.contentType != "" {
			req.Header.Set("Content-Type", c.contentType)
		}
		Sign(req, []byte(c.body), suiteCreds, "us-east-1", "service", suiteTime)
		want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=" +
			c.signedHeaders + ", Signature=" + c.signature
		if got := req.Header.Get("Authorization"); got != want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, want)
		}
		if req.Header.Get("X-Amz-Date") != "20150830T123600Z" {
			t.Errorf("%s: X-Amz-Date %q", c.name, req.Header.Get("X-Amz-Date"))
		}
	}
}

// Temporary credentials add a signed X-Amz-Security-Token.
func TestSignWithSessionToken(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://bedrock-runtime.us-east-1.amazonaws.com/model/m/converse", nil)
	c := suiteCreds
	c.SessionToken = "session-token"
	Sign(req, []byte("{}"), c, "us-east-1", "bedrock", suiteTime)
	if req.Header.Get("X-Amz-Security-Token") != "session-token" ||
		!strings.Contains(req.Header.Get("Authorization"), "SignedHeaders=host;x-amz-date;x-amz-security-token,") ||
		!strings.Contains(req.Header.Get("Authorization"), "/us-east-1/bedrock/aws4_request") {
		t.Fatalf("authorization: %s", req.Header.Get("Authorization"))
	}
}

// SigV4 encodes the path twice for every service but S3, so an escaped
// slash in a Bedrock inference profile ARN is signed as %252F.
func TestCanonicalURIEncodesTwice(t *testing.T) {
	u, _ := url.Parse("https://bedrock-runtime.us-east-1.amazonaws.com/model/arn:aws:bedrock:us-east-1:123456789012:inference-profile%2Fus.meta.llama4/converse")
	want := "/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A123456789012%3Ainference-profile%252Fus.meta.llama4/converse"
	if got := canonicalURI(u); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got := canonicalURI(&url.URL{}); got != "/" {
		t.Fatalf("empty path: %q", got)
	}
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func files(m map[string]string) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		if v, ok := m[name]; ok {
			return []byte(v), nil
		}
		return nil, errors.New("no such file")
	}
}

func TestStaticCredentials(t *testing.T) {
	p := &Provider{Getenv: env(map[string]string{"AWS_ACCESS_KEY_ID": "AKID", "AWS_SECRET_ACCESS_KEY": "secret", "AWS_SESSION_TOKEN": "tok",
		"AWS_ROLE_ARN": "arn:aws:iam::1:role/r", "AWS_WEB_IDENTITY_TOKEN_FILE": "/token"}), Now: time.Now}
	c, err := p.Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "AKID" || c.SecretAccessKey != "secret" || c.SessionToken != "tok" || !c.Expires.IsZero() {
		t.Fatalf("environment keys come first: %+v %v", c, err)
	}
}

func TestWebIdentityCredentials(t *testing.T) {
	var calls atomic.Int32
	var gotToken, gotRole, gotAction atomic.Value
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = r.ParseForm()
		gotToken.Store(r.PostForm.Get("WebIdentityToken"))
		gotRole.Store(r.PostForm.Get("RoleArn"))
		gotAction.Store(r.PostForm.Get("Action") + " " + r.PostForm.Get("Version"))
		fmt.Fprintf(w, `<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleWithWebIdentityResult>
    <Credentials>
      <SessionToken>session-%d</SessionToken>
      <SecretAccessKey>secret</SecretAccessKey>
      <Expiration>2026-11-29T13:00:00Z</Expiration>
      <AccessKeyId>ASIA%d</AccessKeyId>
    </Credentials>
  </AssumeRoleWithWebIdentityResult>
</AssumeRoleWithWebIdentityResponse>`, calls.Load(), calls.Load())
	}))
	defer sts.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	tokens := map[string]string{"/var/run/secrets/eks.amazonaws.com/serviceaccount/token": "jwt-1\n"}
	p := &Provider{
		Getenv: env(map[string]string{"AWS_ROLE_ARN": "arn:aws:iam::123456789012:role/agentgw",
			"AWS_WEB_IDENTITY_TOKEN_FILE": "/var/run/secrets/eks.amazonaws.com/serviceaccount/token", "AWS_ENDPOINT_URL_STS": sts.URL}),
		ReadFile: files(tokens), Client: sts.Client(), Now: func() time.Time { return now },
	}
	c, err := p.Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "ASIA1" || c.SessionToken != "session-1" || !c.Expires.Equal(time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC)) {
		t.Fatalf("credentials: %+v %v", c, err)
	}
	if gotToken.Load() != "jwt-1" || gotRole.Load() != "arn:aws:iam::123456789012:role/agentgw" || gotAction.Load() != "AssumeRoleWithWebIdentity 2011-06-15" {
		t.Fatalf("sts request: token %v role %v action %v", gotToken.Load(), gotRole.Load(), gotAction.Load())
	}
	now = now.Add(50 * time.Minute)
	if c, _ := p.Retrieve(context.Background()); c.AccessKeyID != "ASIA1" || calls.Load() != 1 {
		t.Fatalf("credentials are cached until 5 minutes before expiry: %s, %d calls", c.AccessKeyID, calls.Load())
	}
	now = now.Add(6 * time.Minute) // 4 minutes left
	tokens["/var/run/secrets/eks.amazonaws.com/serviceaccount/token"] = "jwt-2"
	if c, err := p.Retrieve(context.Background()); err != nil || c.AccessKeyID != "ASIA2" || gotToken.Load() != "jwt-2" {
		t.Fatalf("renewal re-reads the rotated token: %+v %v token %v", c, err, gotToken.Load())
	}
}

func TestWebIdentityError(t *testing.T) {
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<ErrorResponse><Error><Code>AccessDenied</Code><Message>Not authorized</Message></Error></ErrorResponse>`)
	}))
	defer sts.Close()
	p := &Provider{Getenv: env(map[string]string{"AWS_ROLE_ARN": "r", "AWS_WEB_IDENTITY_TOKEN_FILE": "/t", "AWS_ENDPOINT_URL_STS": sts.URL}),
		ReadFile: files(map[string]string{"/t": "jwt"}), Client: sts.Client(), Now: time.Now}
	if _, err := p.Retrieve(context.Background()); err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("want the STS error, got %v", err)
	}
	p.ReadFile = files(nil)
	if _, err := p.Retrieve(context.Background()); err == nil || !strings.Contains(err.Error(), "read web identity token") {
		t.Fatalf("want a token file error, got %v", err)
	}
}

func TestPodIdentityCredentials(t *testing.T) {
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "pod-token" || r.URL.Path != "/v1/credentials" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"AccessKeyId":"ASIAPOD","SecretAccessKey":"secret","Token":"tok","AccountId":"123456789012","Expiration":"2026-11-29T18:00:00Z"}`)
	}))
	defer agent.Close()
	p := &Provider{Getenv: env(map[string]string{"AWS_CONTAINER_CREDENTIALS_FULL_URI": agent.URL + "/v1/credentials",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": "/var/run/secrets/pods.eks.amazonaws.com/serviceaccount/eks-pod-identity-token"}),
		ReadFile: files(map[string]string{"/var/run/secrets/pods.eks.amazonaws.com/serviceaccount/eks-pod-identity-token": "pod-token\n"}),
		Client:   agent.Client(), Now: func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) }}
	c, err := p.Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "ASIAPOD" || c.SessionToken != "tok" || c.Expires.Hour() != 18 {
		t.Fatalf("credentials: %+v %v", c, err)
	}
}

// Over plain HTTP, only the Pod Identity and ECS addresses and loopback
// are trusted to hand out credentials.
func TestContainerHostMustBeTrusted(t *testing.T) {
	p := &Provider{Getenv: env(map[string]string{"AWS_CONTAINER_CREDENTIALS_FULL_URI": "http://evil.example.com/creds"}), Client: http.DefaultClient, Now: time.Now}
	if _, err := p.Retrieve(context.Background()); err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Fatalf("want an untrusted host error, got %v", err)
	}
	for _, h := range []string{"169.254.170.2", "169.254.170.23", "fd00:ec2::23", "127.0.0.1", "::1", "localhost"} {
		if !trustedContainerHost(h) {
			t.Errorf("%s should be trusted", h)
		}
	}
	if trustedContainerHost("10.0.0.1") {
		t.Error("an arbitrary address must not be trusted")
	}
}

func TestNoCredentials(t *testing.T) {
	p := &Provider{Getenv: env(nil), Now: time.Now}
	if _, err := p.Retrieve(context.Background()); err == nil || !strings.Contains(err.Error(), "no AWS credentials found") {
		t.Fatalf("got %v", err)
	}
}
