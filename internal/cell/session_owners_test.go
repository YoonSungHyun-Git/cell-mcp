package cell

import (
	"runtime"
	"testing"
	"weak"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Live connections beyond the limit must not grow the owner table without bound.
func TestSessionOwnersCapEvictsOldestLive(t *testing.T) {
	var so sessionOwners
	live := make([]*mcp.ServerSession, 0, maxTrackedSessionOwners+50)
	owners := make([]string, 0, cap(live))
	for i := 0; i < maxTrackedSessionOwners+50; i++ {
		ss := &mcp.ServerSession{}
		live = append(live, ss)
		owners = append(owners, so.ownerForWeak(weak.Make(ss)))
	}
	if got := so.tracked(); got > maxTrackedSessionOwners {
		t.Fatalf("tracked owners = %d, want <= %d", got, maxTrackedSessionOwners)
	}
	// The newest connection keeps its owner key.
	last := len(live) - 1
	if got := so.ownerForWeak(weak.Make(live[last])); got != owners[last] {
		t.Fatalf("newest connection changed owner: %q != %q", got, owners[last])
	}
	// The oldest connection was forgotten and gets a fresh key (its old handles stay unreachable).
	if got := so.ownerForWeak(weak.Make(live[0])); got == owners[0] {
		t.Fatal("oldest live connection kept its owner after eviction")
	}
	runtime.KeepAlive(live)
}

// Entries for collected sessions are reclaimed before any live connection is evicted.
func TestSessionOwnersPrunesCollectedFirst(t *testing.T) {
	var so sessionOwners
	for i := 0; i < maxTrackedSessionOwners-1; i++ {
		so.ownerForWeak(weak.Make(&mcp.ServerSession{}))
	}
	keep := &mcp.ServerSession{}
	owner := so.ownerForWeak(weak.Make(keep))
	runtime.GC()
	runtime.GC()

	so.ownerForWeak(weak.Make(&mcp.ServerSession{}))
	if got := so.tracked(); got > 3 {
		t.Fatalf("tracked owners after GC = %d, want collected entries pruned", got)
	}
	if got := so.ownerForWeak(weak.Make(keep)); got != owner {
		t.Fatalf("live connection lost its owner while collected ones were pruned")
	}
	runtime.KeepAlive(keep)
}
