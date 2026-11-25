package config

import (
	"strings"
	"testing"
	"time"
)

func TestDefaultsAndMerge(t *testing.T) {
	c, err := Parse([]byte(`
auth: {mode: header}
defaults: {max_steps: 10, max_cost_usd: 1}
agents:
  - id: a
    limits: {max_cost_usd: 5, max_duration: 2m}
models:
  - name: m
    backends: [http://x/v1]
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminListen != "127.0.0.1:9090" || !c.Loop.On() || c.Loop.Action != "halt" {
		t.Fatalf("defaults: %+v %+v", c.AdminListen, c.Loop)
	}
	if c.Models[0].Affinity != "run" || c.Models[0].Timeout.Duration != 5*time.Minute {
		t.Fatalf("model defaults: %+v", c.Models[0])
	}
	l := c.LimitsFor("a")
	if l.MaxSteps != 10 || l.MaxCostUSD != 5 || l.MaxDuration.Duration != 2*time.Minute {
		t.Fatalf("merge: %+v", l)
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]string{
		"api_key_env required": `agents: [{id: a}]`,
		"needs backends":       `{auth: {mode: header}, models: [{name: m}]}`,
		"not a configured":     `{auth: {mode: header}, models: [{name: m, backends: [x], fallback: nope}]}`,
		"duplicate agent":      `{auth: {mode: header}, agents: [{id: a}, {id: a}]}`,
		"invalid duration":     `{auth: {mode: header}, run_idle_ttl: soon}`,
	}
	for want, y := range cases {
		if _, err := Parse([]byte(y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	c, err := Load("../../examples/agentgw.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Agents) == 0 || len(c.Models) == 0 {
		t.Fatal("example config should define agents and models")
	}
}
