package membrane

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestDownstreamClientRefusesCrossOriginRedirect(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/mcp", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	client := buildHTTPClient(map[string]string{"Authorization": "Bearer secret"}, "cell-a")
	resp, err := client.Get(origin.URL + "/mcp")
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected cross-origin redirect to be refused")
	}
	if n := leaked.Load(); n != 0 {
		t.Fatalf("Authorization header reached the redirect target %d time(s)", n)
	}
}

func TestDownstreamClientFollowsSameOriginRedirect(t *testing.T) {
	var gotAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/mcp", http.StatusTemporaryRedirect)
			return
		}
		gotAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := buildHTTPClient(map[string]string{"Authorization": "Bearer secret"}, "")
	resp, err := client.Get(srv.URL + "/old")
	if err != nil {
		t.Fatalf("same-origin redirect: %v", err)
	}
	resp.Body.Close()
	if got, _ := gotAuth.Load().(string); got != "Bearer secret" {
		t.Fatalf("Authorization after same-origin redirect = %q", got)
	}
}
