package mesh

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
)

// HopHeader carries the comma-separated chain of Cell IDs traversed by an HTTP/SSE request.
// Used in Phase 4 P2P peering to detect and prevent cyclic routing loops across Cells.
const HopHeader = "X-Cell-Hops"

// DefaultMaxHops limits recursive Cell-to-Cell federation depth.
const DefaultMaxHops = 5

type hopsContextKey struct{}

// WithIncomingHops attaches the upstream request's hop chain to ctx so transitive
// downstream peer calls preserve the full traversal path (A -> B -> C -> A detection).
func WithIncomingHops(ctx context.Context, hops []string) context.Context {
	if len(hops) == 0 {
		return ctx
	}
	return context.WithValue(ctx, hopsContextKey{}, slices.Clone(hops))
}

// IncomingHops retrieves the hop chain propagated from an incoming upstream request.
func IncomingHops(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	hops, _ := ctx.Value(hopsContextKey{}).([]string)
	return slices.Clone(hops)
}

// ParseHops splits a HopHeader value into ordered Cell IDs.
func ParseHops(header string) []string {
	if strings.TrimSpace(header) == "" {
		return nil
	}
	parts := strings.Split(header, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// FormatHops joins Cell IDs into a HopHeader value.
func FormatHops(hops []string) string {
	return strings.Join(hops, ",")
}

// CheckLoop returns true if selfID is already present in hops or maxHops would be exceeded.
func CheckLoop(hops []string, selfID string, maxHops int) bool {
	if maxHops <= 0 {
		maxHops = DefaultMaxHops
	}
	if len(hops) >= maxHops {
		return true
	}
	return slices.Contains(hops, selfID)
}

// AppendHop returns a new hop chain with selfID appended (avoiding adjacent duplicates).
func AppendHop(hops []string, selfID string) []string {
	next := make([]string, 0, len(hops)+1)
	next = append(next, hops...)
	if selfID != "" && !slices.Contains(next, selfID) {
		next = append(next, selfID)
	}
	return next
}

// ComputeAuthProof generates a truncated HMAC-SHA256 cluster membership proof for mDNS TXT
// broadcasts so peers can verify shared-secret membership without ever broadcasting the
// raw authentication token over LAN multicast.
func ComputeAuthProof(secret, cellID, cluster string, port int) string {
	if secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = fmt.Fprintf(mac, "%s|%s|%d", cellID, cluster, port)
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// VerifyAuthProof verifies a peer's mDNS HMAC-SHA256 proof in constant time.
func VerifyAuthProof(secret, cellID, cluster string, port int, proof string) bool {
	if secret == "" {
		return true
	}
	expected := ComputeAuthProof(secret, cellID, cluster, port)
	return hmac.Equal([]byte(expected), []byte(proof))
}
