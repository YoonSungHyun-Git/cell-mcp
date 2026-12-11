package cell

import (
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

type toolPolicy struct {
	cfg config.PolicyConfig
}

func newToolPolicy(cfg config.PolicyConfig) *toolPolicy {
	return &toolPolicy{cfg: cfg}
}

// Check validates whether a qualified tool is permitted under the configured allow/deny/read_only policy.
func (p *toolPolicy) Check(qualifiedName string, tool *mcp.Tool) error {
	if p == nil {
		return nil
	}
	if len(p.cfg.Deny) > 0 && matchesAnyPattern(qualifiedName, p.cfg.Deny) {
		return fmt.Errorf("tool %q is blocked by policy (deny rule)", qualifiedName)
	}
	if len(p.cfg.Allow) > 0 && !matchesAnyPattern(qualifiedName, p.cfg.Allow) {
		return fmt.Errorf("tool %q is blocked by policy (not matched by allow list)", qualifiedName)
	}
	if p.cfg.ReadOnly {
		if tool == nil || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			return fmt.Errorf("tool %q is blocked by read_only policy", qualifiedName)
		}
		if tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint {
			return fmt.Errorf("tool %q is blocked by read_only policy (destructive)", qualifiedName)
		}
	}
	return nil
}

// Allowed reports whether a tool is permitted by the active policy.
func (p *toolPolicy) Allowed(qualifiedName string, tool *mcp.Tool) bool {
	return p.Check(qualifiedName, tool) == nil
}
