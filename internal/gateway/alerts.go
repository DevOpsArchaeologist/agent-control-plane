// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"time"

	"agentgw/internal/alert"
	"agentgw/internal/governor"
	"agentgw/internal/ledger"
	"agentgw/internal/quota"
)

// alert records a budget.alert event, and sends it to the webhook, for
// every threshold the call pushed a run budget or a quota across.
func (s *Server) alert(c *call, u governor.Usage, changes []quota.Change) {
	th := s.cfg.Alerts.Thresholds
	if len(th) == 0 {
		return
	}
	var out []alert.Alert
	add := func(kind, name, key, dim string, before, after, limit float64) {
		for _, t := range alert.Crossed(before, after, limit, th) {
			out = append(out, alert.Alert{Kind: kind, Name: name, Key: key, Dimension: dim,
				Threshold: t, Used: after, Limit: limit})
		}
	}
	if snap, ok, err := s.gov.Snapshot(c.rc.RunID); err == nil && ok {
		tokens := float64(snap.TokensIn + snap.TokensOut)
		add(alert.KindRun, "max_cost_usd", c.rc.RunID, "cost_usd", snap.CostUSD-u.CostUSD, snap.CostUSD, snap.Limits.MaxCostUSD)
		add(alert.KindRun, "max_tokens", c.rc.RunID, "tokens", tokens-float64(u.TokensIn+u.TokensOut), tokens, float64(snap.Limits.MaxTokens))
	}
	for _, ch := range changes {
		r := ch.Rule
		add(alert.KindQuota, r.Name, ch.Key, "requests", float64(ch.Before.Requests), float64(ch.After.Requests), float64(r.MaxRequests))
		add(alert.KindQuota, r.Name, ch.Key, "tokens", float64(ch.Before.Tokens), float64(ch.After.Tokens), float64(r.MaxTokens))
		add(alert.KindQuota, r.Name, ch.Key, "cost_usd", ch.Before.CostUSD, ch.After.CostUSD, r.MaxCostUSD)
	}
	for _, a := range out {
		a.Time, a.RunID, a.AgentID, a.UserID = time.Now().UTC(), c.rc.RunID, c.rc.AgentID, c.rc.UserID
		s.record(c, ledger.Event{Type: ledger.BudgetAlert, Target: a.Name, Detail: map[string]any{
			"kind": a.Kind, "name": a.Name, "key": a.Key, "dimension": a.Dimension,
			"threshold": a.Threshold, "used": a.Used, "limit": a.Limit,
		}})
		if s.notifier != nil {
			s.notifier.Send(a)
		}
	}
}
