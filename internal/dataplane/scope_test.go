package dataplane_test

import (
	"strings"
	"testing"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/dataplane"
)

func TestScopedStoreIsolatesOwners(t *testing.T) {
	root := dataplane.NewStore(dataplane.StoreConfig{Enabled: true})
	defer root.Close()
	a := root.Scoped("session:a")
	b := root.Scoped("session:b")

	blob := put(t)(a.Put("tool", []byte(`[{"x":1}]`), ""))

	if _, ok := a.Get(blob.URI); !ok {
		t.Fatal("owner must resolve its own handle")
	}
	for name, view := range map[string]*dataplane.Store{"other session": b, "unscoped root": root} {
		if _, ok := view.Get(blob.URI); ok {
			t.Errorf("%s resolved a foreign handle", name)
		}
		if len(view.List()) != 0 {
			t.Errorf("%s listed a foreign handle: %+v", name, view.List())
		}
		if view.Delete(blob.URI) {
			t.Errorf("%s deleted a foreign handle", name)
		}
		if _, err := dataplane.ResolveHandleBytes(view, blob.URI); err == nil {
			t.Errorf("%s resolved foreign handle bytes", name)
		}
	}
	if _, ok := a.Get(blob.URI); !ok {
		t.Fatal("handle must survive foreign delete attempts")
	}
	if got := a.List(); len(got) != 1 || got[0].ID != blob.ID {
		t.Fatalf("owner list: %+v", got)
	}
}

func TestHandleIDsAreLongAndUnique(t *testing.T) {
	s := dataplane.NewStore(dataplane.StoreConfig{Enabled: true})
	defer s.Close()
	seen := make(map[string]bool)
	for i := 0; i < 2000; i++ {
		b := put(t)(s.Put("t", []byte("x"), ""))
		if len(b.ID) != 32 || strings.Trim(b.ID, "0123456789abcdef") != "" {
			t.Fatalf("handle id must be 128-bit hex, got %q", b.ID)
		}
		if seen[b.ID] {
			t.Fatalf("duplicate handle id %q", b.ID)
		}
		seen[b.ID] = true
	}
}

// ViewStats must count only the view's own handles, so one session cannot observe another's usage.
func TestViewStatsCountsOnlyOwnHandles(t *testing.T) {
	root := dataplane.NewStore(dataplane.StoreConfig{Enabled: true, MaxMemoryBytes: 1 << 20})
	defer root.Close()
	a := root.Scoped("session:a")
	b := root.Scoped("session:b")

	put(t)(a.Put("tool", []byte(strings.Repeat("a", 100)), ""))
	put(t)(a.Put("tool", []byte(strings.Repeat("a", 50)), ""))
	put(t)(b.Put("tool", []byte(strings.Repeat("b", 7)), ""))

	if st := a.ViewStats(); st.ActiveBlobs != 2 || st.UsedBytes != 150 || st.MaxBytes != 1<<20 {
		t.Errorf("session a stats = %+v, want 2 blobs / 150 bytes / shared max", st)
	}
	if st := b.ViewStats(); st.ActiveBlobs != 1 || st.UsedBytes != 7 {
		t.Errorf("session b stats = %+v, want 1 blob / 7 bytes", st)
	}
	if st := root.Scoped("session:c").ViewStats(); st.ActiveBlobs != 0 || st.UsedBytes != 0 {
		t.Errorf("empty session stats = %+v, want zero usage", st)
	}
}
