// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package governor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"agentgw/internal/config"
)

// Fingerprint hashes the parts of a call (target, canonical arguments) so
// identical calls produce identical fingerprints. encoding/json sorts map
// keys, which makes decoded JSON objects canonical.
func Fingerprint(parts ...any) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, p := range parts {
		if raw, ok := p.(json.RawMessage); ok {
			p = Canonical(raw)
		}
		_ = enc.Encode(p)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// Canonical decodes raw JSON into generic values so it re-encodes with
// sorted keys and normalised whitespace.
func Canonical(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	return v
}

// detectLoop inspects a window of call fingerprints (oldest first) and
// returns a reason if it looks like a runaway loop:
//   - the latest call appears RepeatThreshold times in the window, or
//   - the tail is a block of 2+ calls repeated CycleRepeats times (A,B,A,B,A,B).
func detectLoop(h []string, cfg config.LoopConfig) string {
	n := len(h)
	if n == 0 {
		return ""
	}
	if cfg.RepeatThreshold > 1 {
		last, c := h[n-1], 0
		for _, f := range h {
			if f == last {
				c++
			}
		}
		if c >= cfg.RepeatThreshold {
			return fmt.Sprintf("identical call repeated %d times in last %d calls", c, n)
		}
	}
	k := cfg.CycleRepeats
	if k >= 2 {
		for p := 2; p*k <= n; p++ {
			if isCycle(h[n-p*k:], p) {
				return fmt.Sprintf("cycle of %d calls repeated %d times", p, k)
			}
		}
	}
	return ""
}

func isCycle(s []string, p int) bool {
	for i := p; i < len(s); i++ {
		if s[i] != s[i-p] {
			return false
		}
	}
	return true
}
