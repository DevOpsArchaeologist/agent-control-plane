// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"agentgw/internal/ledger"
	"agentgw/internal/runctx"
)

// fakeNIM is a non-chat inference service (OCR, parse, detection) that
// records the last request it received.
type fakeNIM struct {
	srv    *httptest.Server
	status int
	mu     sync.Mutex
	calls  int
	path   string
	ctype  string
	auth   string
	body   []byte
	header http.Header
}

func newFakeNIM(t *testing.T, status int) *fakeNIM {
	f := &fakeNIM{status: status}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls++
		f.path, f.ctype, f.auth, f.body, f.header = r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("Authorization"), b, r.Header.Clone()
		f.mu.Unlock()
		if f.status != http.StatusOK {
			w.WriteHeader(f.status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"text_detections":[{"text":"Invoice 4471"}]}],"usage":{"prompt_tokens":12,"total_tokens":12}}`)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeNIM) snapshot() (calls int, path, ctype, auth string, body []byte, hdr http.Header) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.path, f.ctype, f.auth, f.body, f.header
}

func servicesYAML(ocr1, ocr2, parse string) string {
	return fmt.Sprintf(`
defaults: {max_steps: 4}
agents:
  - {id: a, api_key_env: KEY_A, allowed_services: [ocr, parse]}
  - {id: b, api_key_env: KEY_B, allowed_services: [embed]}
services:
  - {name: ocr, backends: ["%s", "%s"], paths: [/v1/ocr, /v1/infer], price_per_call: 0.001, api_key_env: NIM_KEY}
  - {name: parse, backends: ["%s"], paths: [/v1/parse]}
`, ocr1, ocr2, parse)
}

const ocrBody = `{"input":[{"type":"image_url","url":"data:image/png;base64,iVBORw0KGgo="}]}`

func (h *harness) service(t *testing.T, key, run, path, ctype string, body []byte) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.gw.URL+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", ctype)
	req.Header.Set(runctx.HeaderRunID, run)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func TestServiceCallIsGovernedAndForwarded(t *testing.T) {
	t.Setenv("NIM_KEY", "nvapi-test")
	ocr := newFakeNIM(t, http.StatusOK)
	h := newHarness(t, servicesYAML(ocr.srv.URL, ocr.srv.URL, ocr.srv.URL))

	resp, b := h.service(t, "key-a", "r1", "/services/ocr/v1/ocr", "application/json", []byte(ocrBody))
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "Invoice 4471") {
		t.Fatalf("ocr call: %d %s", resp.StatusCode, b)
	}
	if resp.Header.Get(HeaderStep) != "1" || resp.Header.Get(runctx.HeaderRunID) != "r1" {
		t.Fatalf("run headers: %v", resp.Header)
	}
	_, path, _, auth, body, hdr := ocr.snapshot()
	if path != "/v1/ocr" || string(body) != ocrBody {
		t.Fatalf("upstream saw %s %q", path, body)
	}
	if auth != "Bearer nvapi-test" || hdr.Get(runctx.HeaderRunID) != "r1" {
		t.Fatalf("upstream auth %q run %q: the service key must replace the agent's key", auth, hdr.Get(runctx.HeaderRunID))
	}
	ev := h.events("r1", ledger.ServiceCall)
	if len(ev) != 1 || ev[0].Target != "ocr" || ev[0].CostUSD != 0.001 || ev[0].TokensIn != 12 || ev[0].Detail["path"] != "/v1/ocr" {
		t.Fatalf("ledger: %+v", ev)
	}
}

func TestServicePolicy(t *testing.T) {
	ocr := newFakeNIM(t, http.StatusOK)
	h := newHarness(t, servicesYAML(ocr.srv.URL, ocr.srv.URL, ocr.srv.URL))
	if resp, b := h.service(t, "key-a", "r1", "/services/ocr/v1/admin/reload", "application/json", []byte(`{}`)); resp.StatusCode != http.StatusForbidden || errorCode(b) != "policy_denied" {
		t.Fatalf("path outside the allow-list: %d %s", resp.StatusCode, b)
	}
	if resp, b := h.service(t, "key-b", "r2", "/services/ocr/v1/ocr", "application/json", []byte(ocrBody)); resp.StatusCode != http.StatusForbidden || errorCode(b) != "policy_denied" {
		t.Fatalf("agent without the service: %d %s", resp.StatusCode, b)
	}
	if resp, _ := h.service(t, "key-a", "r3", "/services/nope/v1/ocr", "application/json", []byte(ocrBody)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown service: %d", resp.StatusCode)
	}
	if calls, _, _, _, _, _ := ocr.snapshot(); calls != 0 {
		t.Fatalf("denied calls reached the service %d times", calls)
	}
}

func TestServiceFailsOverToHealthyBackend(t *testing.T) {
	down := newFakeNIM(t, http.StatusServiceUnavailable)
	up := newFakeNIM(t, http.StatusOK)
	h := newHarness(t, servicesYAML(down.srv.URL, up.srv.URL, up.srv.URL))
	for i := 0; i < 2; i++ { // round-robin may try either backend first
		run := fmt.Sprintf("r%d", i)
		if resp, b := h.service(t, "key-a", run, "/services/ocr/v1/ocr", "application/json", []byte(fmt.Sprintf(`{"page":%d}`, i))); resp.StatusCode != http.StatusOK {
			t.Fatalf("call %d: %d %s", i, resp.StatusCode, b)
		}
	}
}

func TestServiceCallsCountTowardRunBudgetAndLoops(t *testing.T) {
	ocr := newFakeNIM(t, http.StatusOK)
	h := newHarness(t, servicesYAML(ocr.srv.URL, ocr.srv.URL, ocr.srv.URL))
	for i := 0; i < 2; i++ {
		if resp, b := h.service(t, "key-a", "loop", "/services/ocr/v1/ocr", "application/json", []byte(ocrBody)); resp.StatusCode != http.StatusOK {
			t.Fatalf("call %d: %d %s", i, resp.StatusCode, b)
		}
	}
	if resp, b := h.service(t, "key-a", "loop", "/services/ocr/v1/ocr", "application/json", []byte(ocrBody)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third identical page should halt the run as a loop: %d %s", resp.StatusCode, b)
	}
	for i := 0; i < 4; i++ {
		if resp, b := h.service(t, "key-a", "steps", "/services/ocr/v1/ocr", "application/json", []byte(fmt.Sprintf(`{"page":%d}`, i))); resp.StatusCode != http.StatusOK {
			t.Fatalf("page %d: %d %s", i, resp.StatusCode, b)
		}
	}
	if resp, b := h.service(t, "key-a", "steps", "/services/ocr/v1/ocr", "application/json", []byte(`{"page":99}`)); resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(b), "max_steps") {
		t.Fatalf("fifth call should exceed max_steps: %d %s", resp.StatusCode, b)
	}
}

// Property: whatever an agent sends to a service, including multipart
// uploads and binary images, reaches the service byte-for-byte with its
// content type intact.
func TestPropertyServiceBodiesForwardedExactly(t *testing.T) {
	parse := newFakeNIM(t, http.StatusOK)
	h := newHarness(t, servicesYAML(parse.srv.URL, parse.srv.URL, parse.srv.URL))
	run := 0
	rapid.Check(t, func(rt *rapid.T) {
		body := rapid.SliceOfN(rapid.Byte(), 0, 4096).Draw(rt, "body")
		ctype := rapid.SampledFrom([]string{
			"multipart/form-data; boundary=----agentgw7MA4YWxk",
			"application/json", "image/png", "application/octet-stream",
		}).Draw(rt, "contentType")
		run++
		resp, b := h.service(t, "key-a", fmt.Sprintf("prop-%d", run), "/services/parse/v1/parse", ctype, body)
		if resp.StatusCode != http.StatusOK {
			rt.Fatalf("status %d: %s", resp.StatusCode, b)
		}
		_, path, gotType, _, gotBody, _ := parse.snapshot()
		if path != "/v1/parse" || gotType != ctype || !bytes.Equal(gotBody, body) {
			rt.Fatalf("forwarded %s %q (%d bytes), want %q (%d bytes)", path, gotType, len(gotBody), ctype, len(body))
		}
	})
}

func TestServiceRejectsPathTraversal(t *testing.T) {
	ocr := newFakeNIM(t, http.StatusOK)
	h := newHarness(t, fmt.Sprintf(`
agents: [{id: a, api_key_env: KEY_A, allowed_services: [ocr]}]
services: [{name: ocr, backends: ["%s"], paths: ["/v1/*"]}]
`, ocr.srv.URL))
	for _, p := range []string{"/services/ocr/v1/%2e%2e/admin", "/services/ocr/v1/%2e/ocr"} {
		if resp, b := h.service(t, "key-a", "r1", p, "application/json", []byte(`{}`)); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %d %s", p, resp.StatusCode, b)
		}
	}
	if calls, _, _, _, _, _ := ocr.snapshot(); calls != 0 {
		t.Fatalf("traversal reached the service %d times", calls)
	}
}
