package dataplane_test

import (
	"strings"
	"testing"

	"github.com/cell-mcp/cell-mcp/internal/dataplane"
)

func TestScopedStoreIsolatesOwners(t *testing.T) {
	root := dataplane.NewStore(dataplane.StoreConfig{Enabled: true})
	defer root.Close()
	a := root.Scoped("session:a")
	b := root.Scoped("session:b")

	blob := a.Put("tool", []byte(`[{"x":1}]`), "")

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
		b := s.Put("t", []byte("x"), "")
		if len(b.ID) != 32 || strings.Trim(b.ID, "0123456789abcdef") != "" {
			t.Fatalf("handle id must be 128-bit hex, got %q", b.ID)
		}
		if seen[b.ID] {
			t.Fatalf("duplicate handle id %q", b.ID)
		}
		seen[b.ID] = true
	}
}
