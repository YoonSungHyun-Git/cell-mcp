package registry

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRegistryReplaceAndRemove(t *testing.T) {
	reg := New(nil)

	delta1 := reg.ReplaceServerTools("alpha", []*mcp.Tool{
		{Name: "echo", Description: "Echo text"},
		{Name: "sum", Description: "Add two numbers"},
	})
	if len(delta1.Upsert) != 2 || len(delta1.Removed) != 0 {
		t.Fatalf("unexpected delta1: %+v", delta1)
	}

	entry, ok := reg.LookupTool("alpha__echo")
	if !ok || entry.ServerName != "alpha" || entry.OriginalName != "echo" {
		t.Fatalf("LookupTool failed: %+v, %v", entry, ok)
	}
	if entry.Tool.InputSchema == nil {
		t.Fatal("expected default object InputSchema for nil downstream schema")
	}

	// Replace with only echo + new ping -> sum should be reported removed.
	delta2 := reg.ReplaceServerTools("alpha", []*mcp.Tool{
		{Name: "echo", Description: "Echo text v2"},
		{Name: "ping", Description: "Ping server"},
	})
	if len(delta2.Removed) != 1 || delta2.Removed[0] != "alpha__sum" {
		t.Fatalf("expected alpha__sum removed, got %v", delta2.Removed)
	}

	// SearchTools finds keyword match.
	found := reg.SearchTools("ping", 10)
	if len(found) != 1 || found[0].QualifiedName != "alpha__ping" {
		t.Fatalf("SearchTools(ping) = %+v", found)
	}

	// RemoveServer cleans up all entries.
	remTools, _, _ := reg.RemoveServer("alpha")
	if len(remTools) != 2 {
		t.Fatalf("expected 2 removed tools, got %v", remTools)
	}
	if tools, _, _ := reg.Counts(); tools != 0 {
		t.Fatalf("expected 0 tools after remove, got %d", tools)
	}
}
