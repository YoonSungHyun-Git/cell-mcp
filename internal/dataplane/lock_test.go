package dataplane

import (
	"os"
	"strings"
	"testing"
	"time"
)

// A slow spill write must not hold the store lock: Get, Stats and List keep working
// while a large Put is writing its file, and evicted files are removed after unlock.
func TestSpillWriteDoesNotBlockReaders(t *testing.T) {
	store := NewStore(StoreConfig{
		Enabled:        true,
		DiskSpillBytes: 100,
		MaxDiskBytes:   1 << 20,
		SpillDir:       t.TempDir(),
	})
	defer store.Close()

	small, err := store.Put("t", []byte("small payload"), "")
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	testHookBeforeSpillWrite = func() {
		close(entered)
		<-release
	}
	defer func() { testHookBeforeSpillWrite = nil }()

	putDone := make(chan error, 1)
	go func() {
		_, err := store.Put("t", []byte(strings.Repeat("x", 4096)), "")
		putDone <- err
	}()
	<-entered

	readsDone := make(chan struct{})
	go func() {
		defer close(readsDone)
		if _, ok := store.Get(small.ID); !ok {
			t.Error("Get of an existing handle failed during a spill write")
		}
		_ = store.Stats()
		_ = store.List()
	}()
	select {
	case <-readsDone:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("Get/Stats/List waited for the spill file write")
	}

	close(release)
	if err := <-putDone; err != nil {
		t.Fatalf("Put: %v", err)
	}
}

func TestEvictedSpillFilesAreRemovedAfterUnlock(t *testing.T) {
	store := NewStore(StoreConfig{
		Enabled:        true,
		DiskSpillBytes: 100,
		MaxDiskBytes:   1000,
		SpillDir:       t.TempDir(),
	})
	defer store.Close()

	first, err := store.Put("t", []byte(strings.Repeat("a", 600)), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.DiskPath); err != nil {
		t.Fatalf("spill file missing: %v", err)
	}
	if _, err := store.Put("t", []byte(strings.Repeat("b", 600)), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.DiskPath); !os.IsNotExist(err) {
		t.Fatalf("evicted spill file should be deleted, stat err = %v", err)
	}
	store.mu.Lock()
	pending := len(store.pendingRemovals)
	store.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d removals left queued after unlock", pending)
	}
}
