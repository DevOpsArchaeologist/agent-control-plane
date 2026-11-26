// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestA2ARejectsPathTraversal(t *testing.T) {
	hit := false
	peer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	t.Cleanup(peer.Close)
	h := newHarness(t, baseYAML("http://unused", "http://unused", "http://unused")+fmt.Sprintf(`
a2a_peers:
  - name: b
    url: %s/agents/b
`, peer.URL))

	req, _ := http.NewRequest(http.MethodGet, h.gw.URL+"/a2a/b/%2e%2e/admin", nil)
	req.Header.Set("Authorization", "Bearer key-a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || hit {
		t.Fatalf("traversal must be rejected before reaching the peer: status %d, hit %v", resp.StatusCode, hit)
	}
}
