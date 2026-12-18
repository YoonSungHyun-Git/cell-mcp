package config

import (
	"fmt"
	"path"
	"strings"
)

// slashStandIn replaces "/" before glob matching. path.Match treats "/" as a separator
// that "*" and "?" never cross, but tool names may contain "/", so a deny rule such as
// "github__*" would otherwise miss "github__repos/delete". U+E000 is a private-use
// code point that does not occur in tool names or patterns.
const slashStandIn = "\uE000"

// MatchToolPattern reports whether a qualified tool name matches a policy or routing
// glob. "*" matches any run of characters (including "/"), "?" matches one character,
// and [...] classes behave as in path.Match. A malformed pattern never matches;
// ValidateToolPatterns rejects such patterns at load time.
func MatchToolPattern(pattern, name string) bool {
	if pattern == "" {
		return false
	}
	if pattern == name {
		return true
	}
	ok, err := path.Match(strings.ReplaceAll(pattern, "/", slashStandIn), strings.ReplaceAll(name, "/", slashStandIn))
	return err == nil && ok
}

// ValidateToolPatterns returns an error naming the first malformed glob in patterns.
func ValidateToolPatterns(field string, patterns []string) error {
	for i, pat := range patterns {
		if _, err := path.Match(strings.ReplaceAll(pat, "/", slashStandIn), ""); err != nil {
			return fmt.Errorf("%s[%d] %q is not a valid glob: %w", field, i, pat, err)
		}
	}
	return nil
}
