package membrane

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// The assembled page must stay a single self-contained document that works under the
// dashboard's nonce-based CSP: one inline script, no external assets, no leftover markers.
func TestDashboardIsSelfContained(t *testing.T) {
	page, err := assembleDashboard()
	if err != nil {
		t.Fatalf("assembleDashboard: %v", err)
	}
	if n := strings.Count(page, "<script"); n != 1 {
		t.Fatalf("want exactly one <script> element, found %d", n)
	}
	if !strings.Contains(page, "<script>") {
		t.Fatal("the script element must be a bare <script> so the CSP nonce can be injected")
	}
	if strings.Contains(page, "@CELL_") {
		t.Fatal("asset markers were not replaced")
	}
	if loc := regexp.MustCompile(`(?i)\s(src|href)\s*=\s*["']?(https?:)?//`).FindStringIndex(page); loc != nil {
		t.Fatalf("dashboard references an external asset: %q", page[loc[0]:min(loc[1]+40, len(page))])
	}
	if strings.Contains(page, "<link") || strings.Contains(page, "@import") {
		t.Fatal("dashboard must not load stylesheets from elsewhere")
	}
	for _, want := range []string{"const Charts", "refreshHistory", "--att-bg:", "Retry now", "refreshEvents", "What clients see"} {
		if !strings.Contains(page, want) {
			t.Errorf("assembled page is missing %q", want)
		}
	}
}

// Server-provided names reach the DOM only through textContent / data-* attributes.
// Guard the UI sources against the APIs that would parse or evaluate strings.
func TestDashboardScriptsAvoidUnsafeDOMAPIs(t *testing.T) {
	forbidden := regexp.MustCompile(`\.innerHTML|\.outerHTML|insertAdjacentHTML|document\.write|\beval\(|new Function|setTimeout\(\s*['"]|setInterval\(\s*['"]|\son[a-z]+\s*=`)
	err := fs.WalkDir(uiFiles, "ui", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".js") {
			return err
		}
		data, err := uiFiles.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if m := forbidden.FindString(line); m != "" {
				t.Errorf("%s:%d uses %q", path, i+1, m)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestConcatUIFilesRejectsEarlyClosingTags(t *testing.T) {
	if _, err := concatUIFiles([]string{"ui/app.js"}, "</script"); err != nil {
		t.Fatalf("app.js should be accepted: %v", err)
	}
	if _, err := concatUIFiles([]string{"ui/index.html"}, "</script"); err == nil {
		t.Fatal("a file containing </script must be rejected")
	}
}
