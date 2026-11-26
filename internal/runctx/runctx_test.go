// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package runctx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFromRequest(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	c := FromRequest(r, "a")
	if !c.NewRun || !strings.HasPrefix(c.RunID, "run_") {
		t.Fatalf("missing run id should start a new run: %+v", c)
	}

	r.Header.Set(HeaderRunID, "bad id with spaces")
	if c := FromRequest(r, "a"); !c.NewRun {
		t.Fatal("malformed run id must be replaced")
	}

	r.Header.Set(HeaderRunID, "run-1")
	c1, c2 := FromRequest(r, "a"), FromRequest(r, "a")
	if c1.NewRun || c1.RunID != "run-1" {
		t.Fatalf("valid run id must be kept: %+v", c1)
	}
	if c1.TraceParent[3:35] != c2.TraceParent[3:35] {
		t.Fatal("hops of one run must share a trace id")
	}
}
