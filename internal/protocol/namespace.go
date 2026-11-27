package protocol

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Separator separates the downstream server namespace from the original symbol name.
const Separator = "__"

// ResourceScheme is the URI scheme used when wrapping downstream resource URIs
// into globally unique cell-scoped URIs.
const ResourceScheme = "cell"

var validServerNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// ValidateServerName verifies that a server name is safe for use as a namespace prefix.
// Double underscores ("__") are forbidden so qualified names can always be split unambiguously.
func ValidateServerName(name string) error {
	if name == "" {
		return fmt.Errorf("server name must not be empty")
	}
	if strings.Contains(name, Separator) {
		return fmt.Errorf("server name %q must not contain %q", name, Separator)
	}
	if !validServerNameRe.MatchString(name) {
		return fmt.Errorf("server name %q must match %s", name, validServerNameRe.String())
	}
	return nil
}

// QualifyTool creates a namespaced tool name: "{server}__{tool}".
func QualifyTool(server, tool string) string {
	return server + Separator + tool
}

// SplitTool splits a namespaced tool name into server and original tool name.
func SplitTool(qualified string) (server, tool string, ok bool) {
	server, tool, ok = strings.Cut(qualified, Separator)
	if !ok || server == "" || tool == "" {
		return "", "", false
	}
	return server, tool, true
}

// QualifyPrompt creates a namespaced prompt name: "{server}__{prompt}".
func QualifyPrompt(server, prompt string) string {
	return server + Separator + prompt
}

// SplitPrompt splits a namespaced prompt name into server and original prompt name.
func SplitPrompt(qualified string) (server, prompt string, ok bool) {
	server, prompt, ok = strings.Cut(qualified, Separator)
	if !ok || server == "" || prompt == "" {
		return "", "", false
	}
	return server, prompt, true
}

// QualifyResourceURI wraps a downstream resource URI into a lossless, RFC 3986 compliant
// cell-scoped URI: "cell://{server}/resource?uri={escapedRawURI}".
func QualifyResourceURI(server, rawURI string) string {
	u := url.URL{
		Scheme: ResourceScheme,
		Host:   server,
		Path:   "/resource",
	}
	q := url.Values{}
	q.Set("uri", rawURI)
	u.RawQuery = q.Encode()
	return u.String()
}

// SplitResourceURI extracts the downstream server name and original resource URI
// from a cell-scoped resource URI.
func SplitResourceURI(qualifiedURI string) (server, rawURI string, ok bool) {
	u, err := url.Parse(qualifiedURI)
	if err != nil {
		return "", "", false
	}
	if u.Scheme != ResourceScheme || u.Host == "" {
		return "", "", false
	}
	rawURI = u.Query().Get("uri")
	if rawURI == "" {
		return "", "", false
	}
	return u.Host, rawURI, true
}
