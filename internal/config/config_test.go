package config

import (
	"testing"
	"time"
)

func TestParseYAMLAndDefaults(t *testing.T) {
	t.Setenv("TEST_API_TOKEN", "secret-123")

	raw := `
cell:
  name: alpha-cell
  log_level: debug
upstream:
  transport: http
  address: 127.0.0.1:9090
  auth_token: "${TEST_API_TOKEN}"
health:
  check_interval: 5s
servers:
  - name: local-fs
    transport: stdio
    command: /usr/bin/mcp-fs
    args: ["--root", "/tmp"]
    env:
      API_KEY: "${TEST_API_TOKEN}"
  - name: remote-peer
    transport: http
    url: "http://127.0.0.1:8081/mcp"
    headers:
      Authorization: "Bearer ${TEST_API_TOKEN}"
    is_peer: true
`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.Cell.Name != "alpha-cell" {
		t.Fatalf("Cell.Name = %q, want alpha-cell", cfg.Cell.Name)
	}
	if cfg.Cell.ID == "" {
		t.Fatal("expected generated Cell.ID")
	}
	if cfg.Upstream.AuthToken != "secret-123" {
		t.Fatalf("AuthToken = %q, want secret-123", cfg.Upstream.AuthToken)
	}
	if cfg.Health.CheckInterval != 5*time.Second {
		t.Fatalf("CheckInterval = %v, want 5s", cfg.Health.CheckInterval)
	}
	if cfg.Servers[0].Env["API_KEY"] != "secret-123" {
		t.Fatalf("expanded env = %q, want secret-123", cfg.Servers[0].Env["API_KEY"])
	}
	if cfg.Servers[1].Headers["Authorization"] != "Bearer secret-123" {
		t.Fatalf("expanded header = %q", cfg.Servers[1].Headers["Authorization"])
	}
}

func TestValidateRejectsInvalidConfigs(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "duplicate server names",
			yaml: `
servers:
  - name: dup
    transport: stdio
    command: echo
  - name: dup
    transport: stdio
    command: echo
`,
		},
		{
			name: "server name with double underscore",
			yaml: `
servers:
  - name: bad__name
    transport: stdio
    command: echo
`,
		},
		{
			name: "stdio missing command",
			yaml: `
servers:
  - name: nocmd
    transport: stdio
`,
		},
		{
			name: "http missing url",
			yaml: `
servers:
  - name: nourl
    transport: http
`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.yaml)); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}
