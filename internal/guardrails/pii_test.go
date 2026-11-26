// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package guardrails

import (
	"strings"
	"testing"
)

func TestRedactText(t *testing.T) {
	in := "mail jane.doe@example.com ssn 123-45-6789 card 4111 1111 1111 1111 order 1234567890123"
	out, n := RedactText(in)
	if n != 3 {
		t.Fatalf("n = %d, out = %s", n, out)
	}
	for _, leak := range []string{"jane.doe", "123-45-6789", "4111 1111"} {
		if strings.Contains(out, leak) {
			t.Errorf("leaked %q in %s", leak, out)
		}
	}
	if !strings.Contains(out, "1234567890123") {
		t.Error("non-Luhn number must be kept")
	}
}

func TestRedactChatParts(t *testing.T) {
	body := map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": "a@b.io"},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "c@d.io"}}},
	}}
	if n := RedactChat(body); n != 2 {
		t.Fatalf("n = %d", n)
	}
}
