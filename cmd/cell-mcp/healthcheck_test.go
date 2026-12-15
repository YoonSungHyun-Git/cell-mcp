package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHealthcheckURL(t *testing.T) {
	cases := map[string]string{
		"":               "http://127.0.0.1:8080/healthz",
		"0.0.0.0:8080":   "http://127.0.0.1:8080/healthz",
		":9090":          "http://127.0.0.1:9090/healthz",
		"[::]:8080":      "http://127.0.0.1:8080/healthz",
		"127.0.0.1:8081": "http://127.0.0.1:8081/healthz",
		"localhost:8080": "http://localhost:8080/healthz",
		"[::1]:8080":     "http://[::1]:8080/healthz",
	}
	for in, want := range cases {
		got, err := healthcheckURL(in)
		if err != nil {
			t.Fatalf("healthcheckURL(%q): %v", in, err)
		}
		if got != want {
			t.Errorf("healthcheckURL(%q) = %q, want %q", in, got, want)
		}
	}
	if _, err := healthcheckURL("no-port"); err == nil {
		t.Error("expected an error for an address without a port")
	}
}

func TestRunHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().String()

	if err := runHealthcheck(addr, 2*time.Second); err != nil {
		t.Fatalf("healthy server: %v", err)
	}

	status = http.StatusServiceUnavailable
	if err := runHealthcheck(addr, 2*time.Second); err == nil {
		t.Fatal("expected an error for a 503 response")
	}

	// A port nothing listens on must fail.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	l.Close()
	if err := runHealthcheck(closed, time.Second); err == nil {
		t.Fatal("expected an error when nothing is listening")
	}
}
