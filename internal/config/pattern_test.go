package config_test

import (
	"testing"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestMatchToolPatternCrossesSlash(t *testing.T) {
	cases := []struct {
		pat, name string
		want      bool
	}{
		{"github__*", "github__repos/delete", true},
		{"*__delete_*", "fs__delete_dir/sub", true},
		{"*delete*", "git__repos/delete", true},
		{"github__repos/?elete", "github__repos/delete", true},
		{"github__*", "gitlab__repos/delete", false},
		{"rea__list", "rea__list", true},
		{"rea__[ab]*", "rea__alpha/beta", true},
		{"", "anything", false},
		{"[", "[", true}, // exact match still wins for a malformed pattern
		{"[", "x", false},
	}
	for _, c := range cases {
		if got := config.MatchToolPattern(c.pat, c.name); got != c.want {
			t.Errorf("MatchToolPattern(%q, %q) = %v, want %v", c.pat, c.name, got, c.want)
		}
	}
}

func TestValidateRejectsMalformedPolicyGlobs(t *testing.T) {
	cfg := config.Default()
	cfg.Policy.Deny = []string{"github__[*"}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected malformed deny glob to be rejected")
	}
}
