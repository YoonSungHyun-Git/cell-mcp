package main

import (
	"fmt"
	"net"
	"net/http"
	"time"
)

// defaultHealthcheckAddr matches the default upstream listen address.
const defaultHealthcheckAddr = "127.0.0.1:8080"

// healthcheckURL builds the /healthz URL for a gateway listening on listenAddr.
// A wildcard or empty host (0.0.0.0, ::, ":8080") is probed on 127.0.0.1, so the
// check works inside a container that binds every interface.
func healthcheckURL(listenAddr string) (string, error) {
	if listenAddr == "" {
		listenAddr = defaultHealthcheckAddr
	}
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", listenAddr, err)
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz", nil
}

// runHealthcheck probes /healthz once and returns nil only on HTTP 200.
// It is meant for container HEALTHCHECK, where the image has no curl or wget.
func runHealthcheck(listenAddr string, timeout time.Duration) error {
	url, err := healthcheckURL(listenAddr)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned %s", url, resp.Status)
	}
	return nil
}
