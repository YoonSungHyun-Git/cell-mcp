package dataplane_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/dataplane"
)

func TestPutRejectsBlobLargerThanMemoryBudget(t *testing.T) {
	store := dataplane.NewStore(dataplane.StoreConfig{
		Enabled:        true,
		MaxMemoryBytes: 1000,
		DiskSpillBytes: 1 << 20, // keep everything in the memory tier
	})
	defer store.Close()

	if _, err := store.Put("t", []byte(strings.Repeat("x", 2000)), ""); !errors.Is(err, dataplane.ErrBlobTooLarge) {
		t.Fatalf("2000 B into a 1000 B memory budget: err = %v, want ErrBlobTooLarge", err)
	}
	if st := store.Stats(); st.UsedBytes != 0 || st.ActiveBlobs != 0 {
		t.Fatalf("a rejected blob must not be stored: %+v", st)
	}

	for i := 0; i < 3; i++ {
		put(t)(store.Put("t", []byte(strings.Repeat("y", 600)), ""))
		if st := store.Stats(); st.UsedBytes > st.MaxBytes {
			t.Fatalf("after put %d: used %d > max %d", i, st.UsedBytes, st.MaxBytes)
		}
	}
}

func TestPutRejectsBlobLargerThanDiskBudget(t *testing.T) {
	store := dataplane.NewStore(dataplane.StoreConfig{
		Enabled:        true,
		DiskSpillBytes: 100,
		MaxDiskBytes:   1000,
		SpillDir:       t.TempDir(),
	})
	defer store.Close()

	if _, _, err := store.PutWithProfile("t", []byte(strings.Repeat("x", 2000)), ""); !errors.Is(err, dataplane.ErrBlobTooLarge) {
		t.Fatalf("2000 B into a 1000 B disk budget: err = %v, want ErrBlobTooLarge", err)
	}
	for i := 0; i < 3; i++ {
		b := put(t)(store.Put("t", []byte(strings.Repeat("y", 600)), ""))
		if !b.OnDisk {
			t.Fatalf("600 B with a 100 B spill threshold should be on disk")
		}
		if st := store.Stats(); st.UsedDiskBytes > st.MaxDiskBytes || st.DiskBlobs != 1 {
			t.Fatalf("after put %d: %+v", i, st)
		}
	}
}

func TestSpillWriteFailureFallsBackToMemoryOnlyWhenItFits(t *testing.T) {
	// A regular file where the spill directory should be makes every spill write fail.
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := dataplane.NewStore(dataplane.StoreConfig{
		Enabled:        true,
		MaxMemoryBytes: 1000,
		DiskSpillBytes: 100,
		SpillDir:       notADir,
	})
	defer store.Close()

	b := put(t)(store.Put("t", []byte(strings.Repeat("a", 500)), ""))
	if b.OnDisk {
		t.Fatal("a failed spill write must fall back to memory")
	}
	if _, err := store.Put("t", []byte(strings.Repeat("b", 1500)), ""); !errors.Is(err, dataplane.ErrBlobTooLarge) {
		t.Fatalf("fallback larger than the memory budget: err = %v, want ErrBlobTooLarge", err)
	}
	if st := store.Stats(); st.UsedBytes > st.MaxBytes {
		t.Fatalf("used %d > max %d", st.UsedBytes, st.MaxBytes)
	}
}

func TestResolveArgumentsEnforcesPerCallLimit(t *testing.T) {
	store := dataplane.NewStore(dataplane.StoreConfig{Enabled: true, MaxResolveBytes: 1000})
	defer store.Close()
	blob := put(t)(store.Put("t", []byte(strings.Repeat("z", 600)), "text/plain"))

	once, _ := json.Marshal(map[string]any{"a": blob.URI})
	if _, n, err := dataplane.ResolveArguments(store, once, nil); err != nil || n != 600 {
		t.Fatalf("one 600 B handle under a 1000 B limit: n=%d err=%v", n, err)
	}

	cases := map[string]any{
		"exact refs": map[string]any{"a": blob.URI, "b": blob.URI},
		"array refs": map[string]any{"rows": []any{blob.URI, blob.URI, blob.URI}},
		"templates":  map[string]any{"text": "{{" + blob.URI + "}} and {{" + blob.URI + "}}"},
	}
	for name, args := range cases {
		raw, _ := json.Marshal(args)
		if _, _, err := dataplane.ResolveArguments(store, raw, nil); !errors.Is(err, dataplane.ErrResolveLimit) {
			t.Errorf("%s: err = %v, want ErrResolveLimit", name, err)
		}
	}

	// A selector that narrows a large handle stays within the limit.
	rows := make([]map[string]int, 200)
	for i := range rows {
		rows[i] = map[string]int{"id": i}
	}
	rowsJSON, _ := json.Marshal(rows)
	big := put(t)(store.Put("t", rowsJSON, "application/json"))
	if len(rowsJSON) <= 1000 {
		t.Fatalf("test payload should exceed the limit, got %d B", len(rowsJSON))
	}
	sliced, _ := json.Marshal(map[string]any{"rows": big.URI + "#$[0:5]"})
	if _, _, err := dataplane.ResolveArguments(store, sliced, nil); err != nil {
		t.Fatalf("a narrow selector on a large handle should resolve: %v", err)
	}
}
