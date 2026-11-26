package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Context-window handling. A long-running agent run keeps appending to its
// conversation until the prompt no longer fits the model. Without help the
// backend returns a 400, the agent retries, and the run dies. The gateway
// instead tries a fallback model, optionally trims the oldest turns, and
// otherwise returns OpenAI's standard context_length_exceeded error so agent
// frameworks can compact the conversation themselves.

// charsPerToken is deliberately conservative (real tokenizers average about
// 4 characters per token for English), so a trimmed prompt fits.
const charsPerToken = 3

var (
	reMaxContext    = regexp.MustCompile(`(?i)maximum context length is (\d+)`)
	overflowMarkers = []string{
		"context_length_exceeded", "maximum context length", "context window",
		"prompt is too long", "input is too long", "too many tokens",
		"exceeds the context", "max_model_len",
	}
)

// contextOverflow reports whether an upstream error means the prompt did not
// fit, and the model's token limit if the error states it.
func contextOverflow(status int, body []byte) (bool, int) {
	if status != http.StatusBadRequest && status != http.StatusRequestEntityTooLarge &&
		status != http.StatusUnprocessableEntity {
		return false, 0
	}
	low := strings.ToLower(string(body))
	hit := false
	for _, m := range overflowMarkers {
		if strings.Contains(low, m) {
			hit = true
			break
		}
	}
	if !hit {
		return false, 0
	}
	limit := 0
	if m := reMaxContext.FindSubmatch(body); m != nil {
		limit, _ = strconv.Atoi(string(m[1]))
	}
	return true, limit
}

func messageTokens(m any) int {
	b, _ := json.Marshal(m)
	return len(b)/charsPerToken + 4
}

// estimateTokens approximates the prompt size of a chat request.
func estimateTokens(req map[string]any) int {
	n := 0
	msgs, _ := req["messages"].([]any)
	for _, m := range msgs {
		n += messageTokens(m)
	}
	if t, ok := req["tools"]; ok {
		b, _ := json.Marshal(t)
		n += len(b) / charsPerToken
	}
	return n
}

// promptBudget is the part of a context window left for the prompt after
// reserving room for the completion.
func promptBudget(window int, req map[string]any) int {
	reserve := 0
	for _, k := range []string{"max_completion_tokens", "max_tokens"} {
		if v, ok := req[k].(float64); ok && v > 0 {
			reserve = int(v)
			break
		}
	}
	if reserve == 0 || reserve >= window {
		reserve = window / 10
	}
	return window - reserve
}

func role(m any) string {
	mm, _ := m.(map[string]any)
	r, _ := mm["role"].(string)
	return r
}

// trimToFit removes the oldest conversation messages until the request fits
// budget. Leading system and developer messages and the latest message are
// always kept, and tool results are never left without the assistant
// message that requested them. A system note tells the model that history
// was removed. It returns the number of messages removed, or ok=false if
// the request cannot fit.
func trimToFit(req map[string]any, budget int) (removed int, ok bool) {
	msgs, _ := req["messages"].([]any)
	head := 0
	for head < len(msgs) && (role(msgs[head]) == "system" || role(msgs[head]) == "developer") {
		head++
	}
	pinned, rest := msgs[:head], msgs[head:]
	note := map[string]any{"role": "system", "content": ""}

	fixed := messageTokens(note)
	for _, m := range pinned {
		fixed += messageTokens(m)
	}
	if t, ok := req["tools"]; ok {
		b, _ := json.Marshal(t)
		fixed += len(b) / charsPerToken
	}
	restCost := 0
	for _, m := range rest {
		restCost += messageTokens(m)
	}

	i := 0
	for i < len(rest)-1 && fixed+restCost > budget {
		restCost -= messageTokens(rest[i])
		i++
	}
	for i < len(rest)-1 && role(rest[i]) == "tool" {
		restCost -= messageTokens(rest[i])
		i++
	}
	if fixed+restCost > budget {
		return 0, false
	}
	if i == 0 {
		return 0, true
	}
	note["content"] = fmt.Sprintf("[agentgw] %d earlier messages were removed to fit the model's context window.", i)
	out := make([]any, 0, len(pinned)+1+len(rest)-i)
	out = append(out, pinned...)
	out = append(out, note)
	out = append(out, rest[i:]...)
	req["messages"] = out
	return i, true
}

// contextError writes OpenAI's error shape for an oversized prompt, which
// agent frameworks recognize as a signal to summarize and retry.
func contextError(w http.ResponseWriter, est int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"message": fmt.Sprintf("the prompt (about %d tokens) does not fit the context window of any model "+
			"in the fallback chain; summarize or remove earlier messages and retry", est),
		"type": "invalid_request_error",
		"code": "context_length_exceeded",
	}})
}
