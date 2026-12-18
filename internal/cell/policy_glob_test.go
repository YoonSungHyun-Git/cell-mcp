package cell

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestPolicyDenyCoversToolNamesWithSlash(t *testing.T) {
	p := newToolPolicy(config.PolicyConfig{Deny: []string{"github__*"}})
	if err := p.Check("github__repos/delete", &mcp.Tool{Name: "repos/delete"}); err == nil {
		t.Fatal("deny github__* must block github__repos/delete")
	}

	p = newToolPolicy(config.PolicyConfig{Allow: []string{"github__*"}})
	if err := p.Check("github__repos/list", &mcp.Tool{Name: "repos/list"}); err != nil {
		t.Fatalf("allow github__* must admit github__repos/list: %v", err)
	}
}
