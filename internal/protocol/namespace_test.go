package protocol

import "testing"

func TestValidateServerName(t *testing.T) {
	valid := []string{"fs", "github-1", "edge_node.01", "CellA"}
	for _, name := range valid {
		if err := ValidateServerName(name); err != nil {
			t.Errorf("ValidateServerName(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []string{"", "bad__name", "has space", "-leading-dash", "a/b", "server:1"}
	for _, name := range invalid {
		if err := ValidateServerName(name); err == nil {
			t.Errorf("ValidateServerName(%q) expected error, got nil", name)
		}
	}
}

func TestToolAndPromptNamespaceRoundTrip(t *testing.T) {
	qTool := QualifyTool("github", "create_issue")
	if qTool != "github__create_issue" {
		t.Fatalf("got %q, want github__create_issue", qTool)
	}
	srv, tool, ok := SplitTool(qTool)
	if !ok || srv != "github" || tool != "create_issue" {
		t.Fatalf("SplitTool(%q) = (%q, %q, %v)", qTool, srv, tool, ok)
	}

	// Nested peering: cell-b exposes "fs__read_file", cell-a namespaces it as "cell-b__fs__read_file".
	nested := QualifyTool("cell-b", "fs__read_file")
	srv, tool, ok = SplitTool(nested)
	if !ok || srv != "cell-b" || tool != "fs__read_file" {
		t.Fatalf("SplitTool(%q) = (%q, %q, %v)", nested, srv, tool, ok)
	}

	qPrompt := QualifyPrompt("notes", "daily_summary")
	srv, prompt, ok := SplitPrompt(qPrompt)
	if !ok || srv != "notes" || prompt != "daily_summary" {
		t.Fatalf("SplitPrompt(%q) = (%q, %q, %v)", qPrompt, srv, prompt, ok)
	}

	if _, _, ok := SplitTool("no_separator"); ok {
		t.Fatal("expected SplitTool without separator to fail")
	}
}

func TestResourceURIRoundTrip(t *testing.T) {
	cases := []struct {
		server string
		rawURI string
	}{
		{"fs", "file:///tmp/hello world.txt"},
		{"db", "postgres://user:pass@localhost:5432/app?sslmode=disable&schema=public"},
		{"mock", "mock://info/status"},
	}

	for _, tc := range cases {
		qualified := QualifyResourceURI(tc.server, tc.rawURI)
		gotSrv, gotURI, ok := SplitResourceURI(qualified)
		if !ok || gotSrv != tc.server || gotURI != tc.rawURI {
			t.Errorf("round-trip failed for (%q, %q): qualified=%q -> (%q, %q, %v)",
				tc.server, tc.rawURI, qualified, gotSrv, gotURI, ok)
		}
	}
}
