package dataplane_test

import (
	"testing"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/dataplane"
)

// put fails the test when a Put call returns an error.
func put(t *testing.T) func(*dataplane.Blob, error) *dataplane.Blob {
	t.Helper()
	return func(b *dataplane.Blob, err error) *dataplane.Blob {
		t.Helper()
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		return b
	}
}

// putProfile fails the test when a PutWithProfile or PutBinary call returns an error.
func putProfile(t *testing.T) func(*dataplane.Blob, dataplane.Profile, error) (*dataplane.Blob, dataplane.Profile) {
	t.Helper()
	return func(b *dataplane.Blob, p dataplane.Profile, err error) (*dataplane.Blob, dataplane.Profile) {
		t.Helper()
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		return b, p
	}
}
