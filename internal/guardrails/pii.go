// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package guardrails masks sensitive data before prompts leave the trust
// boundary. Pattern matching is a baseline, not a DLP product: it catches
// emails, US SSNs and Luhn-valid card numbers.
package guardrails

import (
	"regexp"
	"strings"
)

var (
	reEmail = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reSSN   = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	reCard  = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
)

// RedactText masks PII in s and returns the result and the number of
// replacements.
func RedactText(s string) (string, int) {
	n := 0
	s = reEmail.ReplaceAllStringFunc(s, func(string) string { n++; return "[REDACTED_EMAIL]" })
	s = reSSN.ReplaceAllStringFunc(s, func(string) string { n++; return "[REDACTED_SSN]" })
	s = reCard.ReplaceAllStringFunc(s, func(m string) string {
		if !luhn(m) {
			return m
		}
		n++
		return "[REDACTED_CARD]"
	})
	return s, n
}

// RedactChat masks PII in the messages of an OpenAI chat request body in
// place. Content may be a string or an array of {type:"text",text:...}
// parts. It returns the number of replacements.
func RedactChat(body map[string]any) int {
	msgs, _ := body["messages"].([]any)
	total := 0
	for _, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		switch c := msg["content"].(type) {
		case string:
			r, n := RedactText(c)
			msg["content"] = r
			total += n
		case []any:
			for _, p := range c {
				part, ok := p.(map[string]any)
				if !ok {
					continue
				}
				if t, ok := part["text"].(string); ok {
					r, n := RedactText(t)
					part["text"] = r
					total += n
				}
			}
		}
	}
	return total
}

func luhn(s string) bool {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
	if len(digits) < 13 || len(digits) > 19 {
		return false
	}
	sum, double := 0, false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}
