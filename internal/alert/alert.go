// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package alert reports spending as it crosses fractions of a limit, such
// as 50%, 80% and 100% of a run's dollar budget or of a quota, so people
// hear about it before the gateway starts refusing calls.
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"sync"
	"time"
)

// Kinds of limit an alert is about.
const (
	KindRun   = "run_budget"
	KindQuota = "quota"
)

// Alert is one threshold crossing. It is recorded in the ledger as a
// budget.alert event and, if configured, posted to a webhook.
type Alert struct {
	Time      time.Time `json:"ts"`
	Kind      string    `json:"kind"`      // run_budget or quota
	Name      string    `json:"name"`      // budget field or quota rule
	Key       string    `json:"key"`       // run ID, agent ID or user ID
	Dimension string    `json:"dimension"` // cost_usd, tokens or requests
	Threshold float64   `json:"threshold"` // fraction of the limit
	Used      float64   `json:"used"`
	Limit     float64   `json:"limit"`
	RunID     string    `json:"run_id,omitempty"`
	AgentID   string    `json:"agent_id,omitempty"`
	UserID    string    `json:"user_id,omitempty"`
}

// Crossed returns the thresholds (fractions, ascending) that usage passed
// on its way from before to after. A limit of zero is not enforced, so it
// has no thresholds.
func Crossed(before, after, limit float64, thresholds []float64) []float64 {
	if limit <= 0 {
		return nil
	}
	var out []float64
	for _, t := range thresholds {
		if before/limit < t && after/limit >= t {
			out = append(out, t)
		}
	}
	return out
}

// Notifier posts alerts to a webhook in the background, so a slow receiver
// never delays a call. When its queue is full, alerts are dropped; the
// ledger still has them.
type Notifier struct {
	url     string
	authEnv string
	timeout time.Duration
	client  *http.Client
	queue   chan Alert
	wg      sync.WaitGroup
}

// NewNotifier starts a notifier. A nil client uses http.DefaultClient.
func NewNotifier(url, authHeaderEnv string, timeout time.Duration, client *http.Client) *Notifier {
	if client == nil {
		client = http.DefaultClient
	}
	n := &Notifier{url: url, authEnv: authHeaderEnv, timeout: timeout, client: client, queue: make(chan Alert, 256)}
	n.wg.Add(1)
	go n.run()
	return n
}

// Send queues an alert. It never blocks.
func (n *Notifier) Send(a Alert) {
	if n == nil {
		return
	}
	select {
	case n.queue <- a:
	default:
	}
}

// Close delivers queued alerts and stops the notifier.
func (n *Notifier) Close() {
	if n == nil {
		return
	}
	close(n.queue)
	n.wg.Wait()
}

func (n *Notifier) run() {
	defer n.wg.Done()
	for a := range n.queue {
		n.post(a)
	}
}

func (n *Notifier) post(a Alert) {
	body, _ := json.Marshal(a)
	ctx, cancel := context.WithTimeout(context.Background(), n.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if v := os.Getenv(n.authEnv); n.authEnv != "" && v != "" {
		req.Header.Set("Authorization", v)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}
