// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package toolpin

import (
	"encoding/json"
	"testing"
)

// FuzzHash checks that Hash never panics and that a definition hashes the
// same after a decode and re-encode round trip.
func FuzzHash(f *testing.F) {
	f.Add([]byte(`{"name":"get_issue","description":"Read an issue","inputSchema":{"type":"object"}}`))
	f.Add([]byte(`{"_meta":{"x":1},"name":"a"}`))
	f.Add([]byte(`[]`))
	f.Fuzz(func(t *testing.T, in []byte) {
		h, err := Hash(in)
		if err != nil {
			return
		}
		var m map[string]any
		if json.Unmarshal(in, &m) != nil {
			t.Fatalf("Hash accepted input that is not an object: %q", in)
		}
		again, _ := json.Marshal(m)
		h2, err := Hash(again)
		if err != nil || h2 != h {
			t.Fatalf("round trip changed the hash: %q", in)
		}
	})
}
