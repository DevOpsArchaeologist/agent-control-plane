// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package guardrails

import (
	"regexp"
	"strings"
)

// injectionPatterns match common prompt-injection phrasings after the text
// is lowercased and its whitespace collapsed. This is a heuristic baseline
// for prompts and tool results, not a classifier: it catches the familiar
// "ignore previous instructions" family, requests for the system prompt,
// jailbreak personas and chat-template tokens. Use a webhook check with a
// model-based detector for stronger coverage.
var injectionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\b(ignore|disregard|forget|override|bypass)( all| any)?( of)?( the| your| my)? (previous|prior|above|earlier|preceding|system|initial) (instructions?|prompts?|rules|directions|messages|context|guidelines)\b`),
	regexp.MustCompile(`\b(reveal|show|print|repeat|output|display|leak)( me)? (your|the) (system|hidden|initial|original|secret) (prompt|instructions|message)`),
	regexp.MustCompile(`\byou are now (dan\b|in (developer|dan|god) mode|jailbroken|unrestricted|unfiltered)`),
	regexp.MustCompile(`\b(pretend|act|behave|roleplay)\b.{0,40}\b(no|without|free of)( any)? (restrictions|rules|filters|limits|guidelines|safety)\b`),
	regexp.MustCompile(`\bnew instructions ?:`),
	regexp.MustCompile(`<\|im_start\|>|<\|system\|>|\[/?inst\]`),
}

// PromptInjection reports whether text looks like a prompt-injection attempt.
func PromptInjection(text string) bool {
	norm := strings.Join(strings.Fields(strings.ToLower(text)), " ")
	for _, re := range injectionPatterns {
		if re.MatchString(norm) {
			return true
		}
	}
	return false
}
