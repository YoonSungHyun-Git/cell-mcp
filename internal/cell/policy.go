package cell

import (
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/protocol"
)

type toolPolicy struct {
	cfg config.PolicyConfig
	// trustOf returns the trust level of a downstream server; ok is false for names
	// that are not downstream servers (e.g. gateway built-ins).
	trustOf func(server string) (trust config.TrustLevel, ok bool)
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
	if err := p.checkTrust(qualifiedName); err != nil {
		return err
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

// checkTrust blocks tools of servers below policy.min_trust unless the server is approved.
func (p *toolPolicy) checkTrust(qualifiedName string) error {
	if p.cfg.MinTrust == "" || p.trustOf == nil {
		return nil
	}
	server, _, ok := protocol.SplitTool(qualifiedName)
	if !ok || slices.Contains(p.cfg.ApprovedServers, server) {
		return nil
	}
	trust, known := p.trustOf(server)
	if !known || trust.Rank() >= p.cfg.MinTrust.Rank() {
		return nil
	}
	return fmt.Errorf("tool %q is hidden by policy: server %q has trust %q, below min_trust %q (add it to policy.approved_servers to allow it)",
		qualifiedName, server, trust, p.cfg.MinTrust)
}

// Allowed reports whether a tool is permitted by the active policy.
func (p *toolPolicy) Allowed(qualifiedName string, tool *mcp.Tool) bool {
	return p.Check(qualifiedName, tool) == nil
}
