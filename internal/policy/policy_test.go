package policy

import (
	"testing"

	"agentgw/internal/config"
)

func TestTool(t *testing.T) {
	a := &config.Agent{Tools: config.ToolPolicy{
		Allow:           []string{"github/*", "jira/get_*"},
		Deny:            []string{"github/delete_*"},
		RequireApproval: []string{"github/merge_*"},
	}}
	cases := map[string]Decision{
		"github/create_issue": Allow,
		"github/delete_repo":  Deny,
		"github/merge_pr":     RequireApproval,
		"jira/get_issue":      Allow,
		"jira/create_issue":   Deny,
		"slack/post":          Deny,
	}
	for target, want := range cases {
		if got := Tool(a, target); got != want {
			t.Errorf("%s: got %s want %s", target, got, want)
		}
	}
}

func TestModelAndPeer(t *testing.T) {
	open := &config.Agent{}
	if !Model(open, "anything") {
		t.Error("empty allowed_models must allow all models")
	}
	if Peer(open, "x") {
		t.Error("peers are default-deny")
	}
	a := &config.Agent{AllowedModels: []string{"gpt-oss-*"}, A2APeers: []string{"*"}}
	if !Model(a, "gpt-oss-120b") || Model(a, "claude") || !Peer(a, "x") {
		t.Error("glob matching broken")
	}
}
