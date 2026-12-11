package mesh

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"time"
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

// MaxProofSkew bounds how far an announcement timestamp may differ from the receiver's clock.
const MaxProofSkew = 2 * time.Minute

// ComputeAuthProof generates a truncated HMAC-SHA256 cluster membership proof for an mDNS
// announcement. It covers every field a receiver uses to build the peer connection (host,
// port, endpoint, transport), the hierarchy role, TTL and a timestamp, so a captured
// announcement cannot be re-pointed elsewhere or replayed indefinitely. The raw token is
// never broadcast.
func ComputeAuthProof(secret string, ann PeerAnnouncement) string {
	if secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	fields := []string{
		"cell-mcp-mdns-v2",
		ann.CellID,
		strings.ToLower(ann.Cluster),
		strings.ToLower(ann.Role),
		strings.ToLower(ann.Transport),
		ann.Host,
		strconv.Itoa(ann.Port),
		ann.Endpoint,
		strconv.FormatUint(uint64(ann.TTL), 10),
		strconv.FormatInt(ann.Timestamp, 10),
	}
	var lenBuf [4]byte
	for _, f := range fields {
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(f)))
		_, _ = mac.Write(lenBuf[:])
		_, _ = mac.Write([]byte(f))
	}
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// VerifyAuthProof verifies a peer announcement's HMAC-SHA256 proof in constant time and
// rejects announcements whose timestamp is missing or outside MaxProofSkew of now.
// An empty secret disables verification (insecure mesh mode; see config validation).
func VerifyAuthProof(secret string, ann PeerAnnouncement, now time.Time) bool {
	if secret == "" {
		return true
	}
	if ann.Timestamp <= 0 || ann.AuthProof == "" {
		return false
	}
	skew := now.Sub(time.Unix(ann.Timestamp, 0))
	if skew < 0 {
		skew = -skew
	}
	if skew > MaxProofSkew {
		return false
	}
	expected := ComputeAuthProof(secret, ann)
	return hmac.Equal([]byte(expected), []byte(ann.AuthProof))
}
