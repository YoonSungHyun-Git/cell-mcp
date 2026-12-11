package membrane

import (
	"embed"
	"fmt"
	"strings"
)

// The dashboard is authored as separate files under ui/ and assembled into a single
// self-contained HTML page at startup: stylesheets are inlined into one <style> element
// and scripts into one <script> element. Keeping exactly one inline script lets the
// dashboard run under the nonce-based Content-Security-Policy with no external assets,
// so the gateway stays a single offline-capable binary.

//go:embed ui/index.html ui/*.css ui/*.js
var uiFiles embed.FS

const (
	uiCSSMarker = "/*@CELL_CSS@*/"
	uiJSMarker  = "/*@CELL_JS@*/"
)

// uiStyles and uiScripts list the embedded assets in the order they are inlined.
var (
	uiStyles  = []string{"ui/app.css"}
	uiScripts = []string{"ui/charts.js", "ui/app.js"}
)

var dashboardHTML = mustAssembleDashboard()

func mustAssembleDashboard() string {
	page, err := assembleDashboard()
	if err != nil {
		panic(err)
	}
	return page
}

func assembleDashboard() (string, error) {
	index, err := uiFiles.ReadFile("ui/index.html")
	if err != nil {
		return "", err
	}
	css, err := concatUIFiles(uiStyles, "</style")
	if err != nil {
		return "", err
	}
	js, err := concatUIFiles(uiScripts, "</script")
	if err != nil {
		return "", err
	}
	page := string(index)
	for _, part := range []struct{ marker, body string }{{uiCSSMarker, css}, {uiJSMarker, js}} {
		if strings.Count(page, part.marker) != 1 {
			return "", fmt.Errorf("dashboard index.html must contain marker %s exactly once", part.marker)
		}
		page = strings.Replace(page, part.marker, part.body, 1)
	}
	if n := strings.Count(page, "<script"); n != 1 {
		return "", fmt.Errorf("dashboard must contain exactly one <script> element, found %d", n)
	}
	return page, nil
}

// concatUIFiles joins embedded files, rejecting any that would close the enclosing
// inline element early.
func concatUIFiles(names []string, forbidden string) (string, error) {
	var b strings.Builder
	for _, name := range names {
		data, err := uiFiles.ReadFile(name)
		if err != nil {
			return "", err
		}
		if strings.Contains(strings.ToLower(string(data)), forbidden) {
			return "", fmt.Errorf("dashboard asset %s must not contain %q", name, forbidden)
		}
		fmt.Fprintf(&b, "/* %s */\n", strings.TrimPrefix(name, "ui/"))
		b.Write(data)
		b.WriteString("\n")
	}
	return b.String(), nil
}
