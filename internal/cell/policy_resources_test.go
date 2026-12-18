package cell

import (
	"context"
	"log/slog"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/protocol"
)

func newPolicyCell(t *testing.T, policy config.PolicyConfig, trust map[string]config.TrustLevel) *Cell {
	t.Helper()
	cfg := config.Default()
	cfg.Policy = policy
	c, err := New(cfg, WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}
	c.policy.trustOf = func(server string) (config.TrustLevel, bool) {
		lvl, ok := trust[server]
		return lvl, ok
	}
	return c
}

func TestMinTrustHidesResourcesAndPrompts(t *testing.T) {
	c := newPolicyCell(t, config.PolicyConfig{MinTrust: config.TrustLocal, ApprovedServers: []string{"reviewed"}},
		map[string]config.TrustLevel{"lan": config.TrustNetwork, "reviewed": config.TrustNetwork, "mine": config.TrustOperator})

	res := []*mcp.Resource{{URI: "file:///notes.md", Name: "notes"}}
	prompts := []*mcp.Prompt{{Name: "summarize"}}
	for _, srv := range []string{"lan", "reviewed", "mine"} {
		c.onOrganelleSync(srv, nil, res, prompts)
	}

	for srv, want := range map[string]bool{"lan": false, "reviewed": true, "mine": true} {
		_, gotRes := c.reg.LookupResource(protocol.QualifyResourceURI(srv, "file:///notes.md"))
		_, gotPrompt := c.reg.LookupPrompt(protocol.QualifyPrompt(srv, "summarize"))
		if gotRes != want || gotPrompt != want {
			t.Errorf("server %s: resource exposed=%v prompt exposed=%v, want %v", srv, gotRes, gotPrompt, want)
		}
	}

	if _, err := c.routePromptGet(context.Background(), protocol.QualifyPrompt("lan", "summarize"), nil); err == nil {
		t.Error("prompts/get on a server below min_trust must fail")
	}
	if _, err := c.routeResourceRead(context.Background(), protocol.QualifyResourceURI("lan", "file:///notes.md"), nil); err == nil {
		t.Error("resources/read on a server below min_trust must fail")
	}
}

func TestDenyRuleHidesPrompts(t *testing.T) {
	c := newPolicyCell(t, config.PolicyConfig{Deny: []string{"github__*"}}, nil)
	c.onOrganelleSync("github", nil, nil, []*mcp.Prompt{{Name: "triage"}})
	c.onOrganelleSync("docs", nil, nil, []*mcp.Prompt{{Name: "triage"}})

	if _, ok := c.reg.LookupPrompt(protocol.QualifyPrompt("github", "triage")); ok {
		t.Error("deny github__* must hide github's prompts")
	}
	if _, ok := c.reg.LookupPrompt(protocol.QualifyPrompt("docs", "triage")); !ok {
		t.Error("prompts of other servers must stay visible")
	}
}
