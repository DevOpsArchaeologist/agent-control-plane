// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package awsauth

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Credentials are an AWS access key, with a session token and expiry when
// they are temporary.
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expires         time.Time // zero for long-lived keys
}

// refreshBefore is how long before expiry temporary credentials are renewed.
const refreshBefore = 5 * time.Minute

// Provider finds credentials in the order AWS SDKs use for these sources:
//
//  1. AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY (and AWS_SESSION_TOKEN)
//  2. AWS_ROLE_ARN and AWS_WEB_IDENTITY_TOKEN_FILE: an EKS service-account
//     role (IRSA), exchanged through STS AssumeRoleWithWebIdentity
//  3. AWS_CONTAINER_CREDENTIALS_FULL_URI or _RELATIVE_URI: EKS Pod Identity
//     or ECS task roles
//
// Temporary credentials are cached and renewed shortly before they expire.
// It is safe for concurrent use.
type Provider struct {
	Getenv   func(string) string
	ReadFile func(string) ([]byte, error)
	Client   *http.Client
	Now      func() time.Time

	mu     sync.Mutex
	cached Credentials
}

// NewProvider reads the process environment and calls AWS with client.
func NewProvider(client *http.Client) *Provider {
	return &Provider{Getenv: os.Getenv, ReadFile: os.ReadFile, Client: client, Now: time.Now}
}

// Retrieve returns current credentials.
func (p *Provider) Retrieve(ctx context.Context) (Credentials, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c := p.cached; c.AccessKeyID != "" && (c.Expires.IsZero() || p.Now().Before(c.Expires.Add(-refreshBefore))) {
		return c, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := p.fetch(ctx)
	if err != nil {
		return Credentials{}, err
	}
	p.cached = c
	return c, nil
}

func (p *Provider) fetch(ctx context.Context) (Credentials, error) {
	if id, secret := p.Getenv("AWS_ACCESS_KEY_ID"), p.Getenv("AWS_SECRET_ACCESS_KEY"); id != "" && secret != "" {
		return Credentials{AccessKeyID: id, SecretAccessKey: secret, SessionToken: p.Getenv("AWS_SESSION_TOKEN")}, nil
	}
	if role, file := p.Getenv("AWS_ROLE_ARN"), p.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE"); role != "" && file != "" {
		return p.webIdentity(ctx, role, file)
	}
	if full, rel := p.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI"), p.Getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"); full != "" || rel != "" {
		if full == "" {
			full = "http://169.254.170.2" + rel
		}
		return p.container(ctx, full)
	}
	return Credentials{}, errors.New("no AWS credentials found: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, " +
		"or run with an EKS service-account role (IRSA) or EKS Pod Identity")
}

// webIdentity exchanges the projected service-account token for temporary
// credentials. The token file is read on every renewal, since the kubelet
// rotates it.
func (p *Provider) webIdentity(ctx context.Context, role, file string) (Credentials, error) {
	token, err := p.ReadFile(file)
	if err != nil {
		return Credentials{}, fmt.Errorf("read web identity token: %w", err)
	}
	endpoint := p.Getenv("AWS_ENDPOINT_URL_STS")
	if endpoint == "" {
		endpoint = "https://sts.amazonaws.com/"
		if region := p.region(); region != "" {
			endpoint = "https://sts." + region + ".amazonaws.com/"
		}
	}
	session := p.Getenv("AWS_ROLE_SESSION_NAME")
	if session == "" {
		session = fmt.Sprintf("agentgw-%d", p.Now().Unix())
	}
	form := url.Values{
		"Action":           {"AssumeRoleWithWebIdentity"},
		"Version":          {"2011-06-15"},
		"RoleArn":          {role},
		"RoleSessionName":  {session},
		"WebIdentityToken": {strings.TrimSpace(string(token))},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return Credentials{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	body, status, err := p.do(req)
	if err != nil {
		return Credentials{}, fmt.Errorf("sts AssumeRoleWithWebIdentity: %w", err)
	}
	if status != http.StatusOK {
		return Credentials{}, fmt.Errorf("sts AssumeRoleWithWebIdentity returned %d: %s", status, snippet(body))
	}
	var r struct {
		Credentials struct {
			AccessKeyID     string `xml:"AccessKeyId"`
			SecretAccessKey string `xml:"SecretAccessKey"`
			SessionToken    string `xml:"SessionToken"`
			Expiration      string `xml:"Expiration"`
		} `xml:"AssumeRoleWithWebIdentityResult>Credentials"`
	}
	if err := xml.Unmarshal(body, &r); err != nil {
		return Credentials{}, fmt.Errorf("sts AssumeRoleWithWebIdentity response: %w", err)
	}
	c := r.Credentials
	return temporary(c.AccessKeyID, c.SecretAccessKey, c.SessionToken, c.Expiration, "sts")
}

// container fetches credentials from the EKS Pod Identity agent or the ECS
// credentials endpoint. Over plain HTTP only those link-local addresses and
// loopback are trusted, as in AWS SDKs.
func (p *Provider) container(ctx context.Context, uri string) (Credentials, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return Credentials{}, fmt.Errorf("container credentials URI: %w", err)
	}
	if u.Scheme != "https" && !trustedContainerHost(u.Hostname()) {
		return Credentials{}, fmt.Errorf("container credentials URI host %q is not trusted over http", u.Hostname())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return Credentials{}, err
	}
	token := p.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN")
	if file := p.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"); file != "" {
		b, err := p.ReadFile(file)
		if err != nil {
			return Credentials{}, fmt.Errorf("read container authorization token: %w", err)
		}
		token = strings.TrimSpace(string(b))
	}
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	body, status, err := p.do(req)
	if err != nil {
		return Credentials{}, fmt.Errorf("container credentials: %w", err)
	}
	if status != http.StatusOK {
		return Credentials{}, fmt.Errorf("container credentials returned %d: %s", status, snippet(body))
	}
	var r struct {
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string `json:"SecretAccessKey"`
		Token           string `json:"Token"`
		Expiration      string `json:"Expiration"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return Credentials{}, fmt.Errorf("container credentials response: %w", err)
	}
	return temporary(r.AccessKeyID, r.SecretAccessKey, r.Token, r.Expiration, "container credentials")
}

func temporary(id, secret, token, expiration, source string) (Credentials, error) {
	if id == "" || secret == "" {
		return Credentials{}, fmt.Errorf("%s returned no access key", source)
	}
	exp, err := time.Parse(time.RFC3339, expiration)
	if err != nil {
		return Credentials{}, fmt.Errorf("%s returned expiration %q: %w", source, expiration, err)
	}
	return Credentials{AccessKeyID: id, SecretAccessKey: secret, SessionToken: token, Expires: exp}, nil
}

func trustedContainerHost(host string) bool {
	switch host {
	case "169.254.170.2", "169.254.170.23", "fd00:ec2::23", "localhost":
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (p *Provider) region() string {
	if r := p.Getenv("AWS_REGION"); r != "" {
		return r
	}
	return p.Getenv("AWS_DEFAULT_REGION")
}

func (p *Provider) do(req *http.Request) ([]byte, int, error) {
	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return b, resp.StatusCode, err
}

// snippet keeps error bodies short in logs.
func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
