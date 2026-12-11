package membrane

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestDashboardServesStrictCSPWithoutInlineHandlers(t *testing.T) {
	h := newTestHandler(t, config.UpstreamConfig{Address: "127.0.0.1:8080"}, &stubCalls{})

	fetch := func() (*httptest.ResponseRecorder, string) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec, rec.Body.String()
	}
	rec, body := fetch()
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: %d", rec.Code)
	}

	csp := rec.Header().Get("Content-Security-Policy")
	m := regexp.MustCompile(`script-src 'nonce-([A-Za-z0-9+/=]+)'`).FindStringSubmatch(csp)
	if m == nil {
		t.Fatalf("missing nonce-based script-src in CSP: %q", csp)
	}
	if scriptSrc := regexp.MustCompile(`script-src[^;]*`).FindString(csp); strings.Contains(scriptSrc, "unsafe-inline") {
		t.Fatalf("CSP must not allow inline scripts: %q", csp)
	}
	if !strings.Contains(body, `<script nonce="`+m[1]+`">`) {
		t.Fatal("dashboard script tag does not carry the CSP nonce")
	}
	for _, want := range []string{"frame-ancestors 'none'", "default-src 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q: %q", want, csp)
		}
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing X-Content-Type-Options: nosniff")
	}

	// Inline event handler attributes would be blocked by the CSP and are where untrusted
	// names used to be spliced into JavaScript.
	if loc := regexp.MustCompile(`(?i)\son[a-z]+\s*=`).FindStringIndex(body); loc != nil {
		t.Fatalf("dashboard contains an inline event handler: %q", body[loc[0]:min(loc[1]+40, len(body))])
	}

	rec2, _ := fetch()
	if rec2.Header().Get("Content-Security-Policy") == csp {
		t.Fatal("CSP nonce must change per response")
	}
}
