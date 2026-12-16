package dataplane

import (
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// RefPrefix is the URI prefix identifying a Zero-Copy Data Plane handle.
const RefPrefix = "cell-ref://"

// Format classifies the structural format of a stored payload.
type Format string

const (
	FormatJSONArray  Format = "json_array"
	FormatJSONObject Format = "json_object"
	FormatCSV        Format = "csv"
	FormatText       Format = "text"
	FormatBinary     Format = "binary"
)

// Blob represents a raw payload stored in the Zero-Copy Data Plane (either in RAM or spilled to disk).
type Blob struct {
	ID         string    `json:"id"`
	URI        string    `json:"uri"`
	SourceTool string    `json:"source_tool"`
	Format     Format    `json:"format"`
	MIMEType   string    `json:"mime_type"`
	SizeBytes  int       `json:"size_bytes"`
	OnDisk     bool      `json:"on_disk,omitempty"`
	SHA256     string    `json:"sha256"`
	Summary    string    `json:"summary"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Accesses   int64     `json:"accesses"`
	Data       []byte    `json:"-"`
	DiskPath   string    `json:"-"`
	// Owner scopes the handle to the client session that created it (see Store.Scoped).
	Owner string `json:"-"`
}

// ReadBytes returns the raw payload bytes whether stored in RAM or spilled to a temp file.
func (b *Blob) ReadBytes() ([]byte, error) {
	if b == nil {
		return nil, fmt.Errorf("nil blob")
	}
	if !b.OnDisk {
		return b.Data, nil
	}
	return os.ReadFile(b.DiskPath)
}

// Stats provides live observability metrics for the Zero-Copy Data Plane.
type Stats struct {
	Enabled                bool   `json:"enabled"`
	ThresholdBytes         int    `json:"threshold_bytes"`
	ActiveBlobs            int    `json:"active_blobs"`
	DiskBlobs              int    `json:"disk_blobs"`
	UsedBytes              int64  `json:"used_bytes"`
	MaxBytes               int64  `json:"max_bytes"`
	UsedDiskBytes          int64  `json:"used_disk_bytes"`
	MaxDiskBytes           int64  `json:"max_disk_bytes"`
	TotalBlobsStored       uint64 `json:"total_blobs_stored"`
	TotalBytesSpilled      uint64 `json:"total_bytes_spilled"`
	TotalBytesResolved     uint64 `json:"total_bytes_resolved"`
	TotalZeroCopyTransfers uint64 `json:"total_zero_copy_transfers"`
	// EstimatedTokensSaved is an estimate (bytes/4), not a tokenizer count. See RecordSpillSavings.
	EstimatedTokensSaved uint64 `json:"estimated_tokens_saved"`
}

// StoreConfig configures memory limits, disk spill threshold/quota, and retention for the Data Plane store.
type StoreConfig struct {
	Enabled        bool
	ThresholdBytes int
	MaxMemoryBytes int64
	DiskSpillBytes int
	MaxDiskBytes   int64
	SpillDir       string
	DefaultTTL     time.Duration
	ReapInterval   time.Duration // Optional background TTL cleanup interval (call Close() to stop)
	// MaxResolveBytes caps the bytes one ResolveArguments call may materialize from handles
	// (default 64 MiB), so repeating a large handle cannot multiply memory use.
	MaxResolveBytes int64
}

// ErrBlobTooLarge is returned when a single payload exceeds the budget of the tier it would
// be stored in (MaxMemoryBytes for RAM, MaxDiskBytes for disk spill).
var ErrBlobTooLarge = errors.New("payload exceeds the data plane storage limit")

// ErrStoreClosed is returned by Put calls that race with Close.
var ErrStoreClosed = errors.New("data plane store is closed")

// Store is a thread-safe, memory- and disk-bounded LRU + TTL store with automatic spill-to-disk
// for very large payloads.
//
// A Store value is a view bound to one owner (client session). Views created with Scoped share
// the same underlying memory/disk budget, but each only sees and resolves its own handles.
// The view returned by NewStore has the empty owner.
type Store struct {
	*storeCore
	owner string
}

type storeCore struct {
	cfg StoreConfig

	mu            sync.Mutex
	items         map[string]*list.Element
	lru           *list.List // front = most recently used
	usedBytes     int64
	usedDiskBytes int64
	diskBlobs     int
	spillDir      string
	ownsSpill     bool
	closed        bool

	// pendingRemovals collects spill files of blobs removed while mu is held. They are
	// deleted by unlock after mu is released, so no file system call runs under mu.
	pendingRemovals []string

	// dirMu serializes creation of the spill directory. It is never held together with mu.
	dirMu sync.Mutex

	closeOnce sync.Once
	closeCh   chan struct{}
	reapDone  chan struct{}

	totalStored    atomic.Uint64
	totalSpilled   atomic.Uint64
	totalResolved  atomic.Uint64
	totalTransfers atomic.Uint64
	tokensSaved    atomic.Uint64
}

// NewStore creates a new bounded Zero-Copy Data Plane Store.
func NewStore(cfg StoreConfig) *Store {
	if cfg.ThresholdBytes <= 0 {
		cfg.ThresholdBytes = 4096
	}
	if cfg.MaxMemoryBytes <= 0 {
		cfg.MaxMemoryBytes = 256 << 20 // 256 MiB
	}
	if cfg.DiskSpillBytes <= 0 {
		cfg.DiskSpillBytes = 10 << 20 // 10 MiB
	}
	if cfg.MaxDiskBytes <= 0 {
		cfg.MaxDiskBytes = 1024 << 20 // 1 GiB
	}
	if cfg.DefaultTTL <= 0 {
		cfg.DefaultTTL = 30 * time.Minute
	}
	if cfg.MaxResolveBytes <= 0 {
		cfg.MaxResolveBytes = 64 << 20 // 64 MiB
	}
	s := &Store{storeCore: &storeCore{
		cfg:      cfg,
		items:    make(map[string]*list.Element),
		lru:      list.New(),
		spillDir: cfg.SpillDir,
		closeCh:  make(chan struct{}),
	}}
	if cfg.ReapInterval > 0 {
		s.reapDone = make(chan struct{})
		go s.reapLoop(cfg.ReapInterval)
	}
	return s
}

func (s *Store) reapLoop(interval time.Duration) {
	defer close(s.reapDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.closeCh:
			return
		case now := <-ticker.C:
			s.mu.Lock()
			s.evictExpiredLocked(now)
			s.unlock()
		}
	}
}

// Scoped returns a view of the same store restricted to handles created by owner.
func (s *Store) Scoped(owner string) *Store {
	if s == nil {
		return nil
	}
	return &Store{storeCore: s.storeCore, owner: owner}
}

// Owner returns the owner this view is bound to.
func (s *Store) Owner() string { return s.owner }

// Enabled reports whether automatic spill-to-handle is enabled.
func (s *Store) Enabled() bool { return s.cfg.Enabled }

// ThresholdBytes returns the payload size threshold above which outputs spill to handles.
func (s *Store) ThresholdBytes() int { return s.cfg.ThresholdBytes }

// MaxResolveBytes returns the per-call cap on bytes materialized from handles.
func (s *Store) MaxResolveBytes() int64 { return s.cfg.MaxResolveBytes }

// unlock releases mu and then deletes spill files of blobs removed while it was held.
func (s *storeCore) unlock() {
	paths := s.pendingRemovals
	s.pendingRemovals = nil
	s.mu.Unlock()
	for _, p := range paths {
		_ = os.Remove(p)
	}
}

// Put stores raw text/JSON bytes, profiles their structure, enforces LRU memory budget, and returns the Blob.
// It returns ErrBlobTooLarge when raw does not fit the budget of its storage tier.
func (s *Store) Put(sourceTool string, raw []byte, mimeType string) (*Blob, error) {
	blob, _, err := s.PutWithProfile(sourceTool, raw, mimeType)
	return blob, err
}

// PutWithProfile stores raw bytes and returns both the stored Blob and its computed Profile
// so callers do not have to parse/profile large payloads twice.
func (s *Store) PutWithProfile(sourceTool string, raw []byte, mimeType string) (*Blob, Profile, error) {
	if err := s.checkFits(len(raw)); err != nil {
		return nil, Profile{}, err
	}
	prof := ProfilePayload(raw)
	if mimeType == "" {
		switch prof.Format {
		case FormatJSONArray, FormatJSONObject:
			mimeType = "application/json"
		case FormatCSV:
			mimeType = "text/csv"
		default:
			mimeType = "text/plain"
		}
	}
	blob, err := s.storePayload(sourceTool, raw, mimeType, prof)
	if err != nil {
		return nil, Profile{}, err
	}
	return blob, prof, nil
}

// PutBinary stores raw binary/image bytes (skipping JSON/CSV text profiling) and returns
// both the Blob and a compact binary Profile.
func (s *Store) PutBinary(sourceTool string, raw []byte, mimeType string) (*Blob, Profile, error) {
	if err := s.checkFits(len(raw)); err != nil {
		return nil, Profile{}, err
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	previewBytes := raw
	if len(previewBytes) > 48 {
		previewBytes = previewBytes[:48]
	}
	prof := Profile{
		Format:  FormatBinary,
		Count:   len(raw),
		Summary: fmt.Sprintf("Binary payload (%s, %d bytes)", mimeType, len(raw)),
		Preview: "base64:" + base64.StdEncoding.EncodeToString(previewBytes) + "...",
	}
	blob, err := s.storePayload(sourceTool, raw, mimeType, prof)
	if err != nil {
		return nil, Profile{}, err
	}
	return blob, prof, nil
}

// spillsToDisk reports whether a payload of size bytes is stored in the disk tier.
func (s *Store) spillsToDisk(size int) bool {
	return s.cfg.DiskSpillBytes > 0 && size >= s.cfg.DiskSpillBytes
}

// checkFits rejects a payload larger than the budget of the tier it would be stored in,
// before any profiling or copying work is done.
func (s *Store) checkFits(size int) error {
	if s.spillsToDisk(size) {
		if s.cfg.MaxDiskBytes > 0 && int64(size) > s.cfg.MaxDiskBytes {
			return fmt.Errorf("%w: %d bytes > max_disk %d bytes", ErrBlobTooLarge, size, s.cfg.MaxDiskBytes)
		}
		return nil
	}
	if int64(size) > s.cfg.MaxMemoryBytes {
		return fmt.Errorf("%w: %d bytes > max_memory %d bytes", ErrBlobTooLarge, size, s.cfg.MaxMemoryBytes)
	}
	return nil
}

func (s *Store) storePayload(sourceTool string, raw []byte, mimeType string, prof Profile) (*Blob, error) {
	sum := sha256.Sum256(raw)
	now := time.Now()

	id := generateRefID()
	blob := &Blob{
		ID:         id,
		URI:        RefPrefix + id,
		SourceTool: sourceTool,
		Owner:      s.owner,
		Format:     prof.Format,
		MIMEType:   mimeType,
		SizeBytes:  len(raw),
		SHA256:     hex.EncodeToString(sum[:]),
		Summary:    prof.Summary,
		CreatedAt:  now,
		ExpiresAt:  now.Add(s.cfg.DefaultTTL),
	}

	// File I/O happens before taking mu, so a slow disk never blocks Get, Stats or the reaper.
	if s.spillsToDisk(len(raw)) {
		if path, err := s.writeSpillFile(id, raw); err == nil {
			blob.OnDisk = true
			blob.DiskPath = path
		} else if int64(len(raw)) > s.cfg.MaxMemoryBytes {
			// The disk write failed and the payload does not fit the memory tier either.
			return nil, fmt.Errorf("%w: spill to disk failed (%v) and %d bytes > max_memory %d bytes",
				ErrBlobTooLarge, err, len(raw), s.cfg.MaxMemoryBytes)
		}
	}
	if !blob.OnDisk {
		copied := make([]byte, len(raw))
		copy(copied, raw)
		blob.Data = copied
	}

	s.mu.Lock()
	if s.closed {
		if blob.DiskPath != "" {
			s.pendingRemovals = append(s.pendingRemovals, blob.DiskPath)
		}
		s.unlock()
		return nil, ErrStoreClosed
	}
	if _, taken := s.items[id]; taken {
		// 128-bit random IDs do not collide in practice; refuse rather than overwrite.
		if blob.DiskPath != "" {
			s.pendingRemovals = append(s.pendingRemovals, blob.DiskPath)
		}
		s.unlock()
		return nil, fmt.Errorf("data plane handle id collision")
	}
	s.evictExpiredLocked(now)
	if blob.OnDisk {
		s.diskBlobs++
		s.usedDiskBytes += int64(blob.SizeBytes)
	} else {
		s.usedBytes += int64(blob.SizeBytes)
	}
	elem := s.lru.PushFront(blob)
	s.items[id] = elem
	s.evictToBudgetLocked()
	s.unlock()

	s.totalStored.Add(1)
	s.totalSpilled.Add(uint64(len(raw)))
	return blob, nil
}

// testHookBeforeSpillWrite, when set by a test, runs before a spill file is written.
var testHookBeforeSpillWrite func()

// writeSpillFile writes raw to a new file in the spill directory without holding mu.
func (s *Store) writeSpillFile(id string, raw []byte) (string, error) {
	dir, err := s.ensureSpillDir()
	if err != nil {
		return "", err
	}
	if testHookBeforeSpillWrite != nil {
		testHookBeforeSpillWrite()
	}
	path := filepath.Join(dir, id+".blob")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// ensureSpillDir returns the spill directory, creating it on first use.
func (s *Store) ensureSpillDir() (string, error) {
	s.dirMu.Lock()
	defer s.dirMu.Unlock()

	s.mu.Lock()
	dir, closed := s.spillDir, s.closed
	s.mu.Unlock()
	if closed {
		return "", ErrStoreClosed
	}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		return dir, nil
	}

	created, err := os.MkdirTemp("", "cell-mcp-blobs-*")
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = os.RemoveAll(created)
		return "", ErrStoreClosed
	}
	s.spillDir = created
	s.ownsSpill = true
	s.mu.Unlock()
	return created, nil
}

// Get retrieves a non-expired Blob by ID (or full cell-ref:// URI) and updates LRU recency.
func (s *Store) Get(idOrURI string) (*Blob, bool) {
	id := StripRefPrefix(idOrURI)
	if id == "" {
		return nil, false
	}

	s.mu.Lock()
	defer s.unlock()

	elem, ok := s.items[id]
	if !ok {
		return nil, false
	}
	blob := elem.Value.(*Blob)
	if blob.Owner != s.owner {
		return nil, false
	}
	if !blob.ExpiresAt.IsZero() && time.Now().After(blob.ExpiresAt) {
		s.removeElementLocked(elem)
		return nil, false
	}
	blob.Accesses++
	s.lru.MoveToFront(elem)
	return blob, true
}

// Delete removes a blob immediately from the store (deleting its temp file if spilled to disk).
func (s *Store) Delete(idOrURI string) bool {
	id := StripRefPrefix(idOrURI)
	s.mu.Lock()
	defer s.unlock()
	elem, ok := s.items[id]
	if !ok || elem.Value.(*Blob).Owner != s.owner {
		return false
	}
	s.removeElementLocked(elem)
	return true
}

// Close stops the background TTL reaper, removes all stored blobs, and cleans up
// any temporary spill directory created by this Store.
func (s *Store) Close() {
	s.closeOnce.Do(func() {
		if s.closeCh != nil {
			close(s.closeCh)
		}
		if s.reapDone != nil {
			<-s.reapDone
		}
	})

	// Wait for an in-flight spill directory creation, then mark the store closed so
	// later Put calls do not recreate it.
	s.dirMu.Lock()
	s.mu.Lock()
	s.closed = true
	for e := s.lru.Front(); e != nil; {
		next := e.Next()
		s.removeElementLocked(e)
		e = next
	}
	dir := s.spillDir
	owns := s.ownsSpill
	s.ownsSpill = false
	s.unlock()
	s.dirMu.Unlock()

	if owns && dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// List returns metadata snapshots (without raw Data) of this view's live blobs, newest first.
func (s *Store) List() []Blob {
	s.mu.Lock()
	defer s.unlock()

	s.evictExpiredLocked(time.Now())
	out := make([]Blob, 0, s.lru.Len())
	for e := s.lru.Front(); e != nil; e = e.Next() {
		b := e.Value.(*Blob)
		if b.Owner != s.owner {
			continue
		}
		out = append(out, Blob{
			ID:         b.ID,
			URI:        b.URI,
			SourceTool: b.SourceTool,
			Format:     b.Format,
			MIMEType:   b.MIMEType,
			SizeBytes:  b.SizeBytes,
			OnDisk:     b.OnDisk,
			SHA256:     b.SHA256,
			Summary:    b.Summary,
			CreatedAt:  b.CreatedAt,
			ExpiresAt:  b.ExpiresAt,
			Accesses:   b.Accesses,
		})
	}
	return out
}

// Token savings are estimates at 4 bytes per token and are counted at two points that do
// not overlap:
//   - RecordSpillSavings: input tokens the model did not read, because a result of rawBytes
//     reached it as a handle card of cardBytes.
//   - RecordZeroCopyTransfer: output tokens the model did not write, because a handle was
//     resolved into another tool's arguments instead of the model repeating the data.
//
// One payload is therefore counted once when it spills and again each time it is resolved.

// RecordSpillSavings records the estimated input tokens saved when rawBytes are replaced by
// a handle card of cardBytes.
func (s *Store) RecordSpillSavings(rawBytes, cardBytes int) {
	if rawBytes > cardBytes {
		savedBytes := rawBytes - cardBytes
		s.tokensSaved.Add(uint64(savedBytes / 4))
	}
}

// RecordZeroCopyTransfer records a direct handle-to-tool transfer and the estimated output
// tokens the model did not have to generate to pass resolvedBytes along.
func (s *Store) RecordZeroCopyTransfer(resolvedBytes int) {
	s.totalTransfers.Add(1)
	if resolvedBytes > 0 {
		s.totalResolved.Add(uint64(resolvedBytes))
		s.tokensSaved.Add(uint64(resolvedBytes / 4))
	}
}

// Stats returns a thread-safe telemetry snapshot.
func (s *Store) Stats() Stats {
	s.mu.Lock()
	s.evictExpiredLocked(time.Now())
	active := s.lru.Len()
	used := s.usedBytes
	usedDisk := s.usedDiskBytes
	disk := s.diskBlobs
	s.unlock()

	return Stats{
		Enabled:                s.cfg.Enabled,
		ThresholdBytes:         s.cfg.ThresholdBytes,
		ActiveBlobs:            active,
		DiskBlobs:              disk,
		UsedBytes:              used,
		MaxBytes:               s.cfg.MaxMemoryBytes,
		UsedDiskBytes:          usedDisk,
		MaxDiskBytes:           s.cfg.MaxDiskBytes,
		TotalBlobsStored:       s.totalStored.Load(),
		TotalBytesSpilled:      s.totalSpilled.Load(),
		TotalBytesResolved:     s.totalResolved.Load(),
		TotalZeroCopyTransfers: s.totalTransfers.Load(),
		EstimatedTokensSaved:   s.tokensSaved.Load(),
	}
}

// ViewStats reports Data Plane usage for this owner view (one client session) next to the
// shared limits. Unlike Stats, it carries no figures about other owners' handles or totals.
type ViewStats struct {
	Enabled        bool  `json:"enabled"`
	ThresholdBytes int   `json:"threshold_bytes"`
	ActiveBlobs    int   `json:"active_blobs"`
	DiskBlobs      int   `json:"disk_blobs"`
	UsedBytes      int64 `json:"used_bytes"`
	UsedDiskBytes  int64 `json:"used_disk_bytes"`
	MaxBytes       int64 `json:"max_bytes"`
	MaxDiskBytes   int64 `json:"max_disk_bytes"`
}

// ViewStats returns usage counted over this view's own live handles.
func (s *Store) ViewStats() ViewStats {
	s.mu.Lock()
	s.evictExpiredLocked(time.Now())
	st := ViewStats{
		Enabled:        s.cfg.Enabled,
		ThresholdBytes: s.cfg.ThresholdBytes,
		MaxBytes:       s.cfg.MaxMemoryBytes,
		MaxDiskBytes:   s.cfg.MaxDiskBytes,
	}
	for e := s.lru.Front(); e != nil; e = e.Next() {
		b := e.Value.(*Blob)
		if b.Owner != s.owner {
			continue
		}
		st.ActiveBlobs++
		if b.DiskPath != "" {
			st.DiskBlobs++
			st.UsedDiskBytes += int64(b.SizeBytes)
		} else {
			st.UsedBytes += int64(b.SizeBytes)
		}
	}
	s.unlock()
	return st
}

func (s *storeCore) evictExpiredLocked(now time.Time) {
	for e := s.lru.Back(); e != nil; {
		prev := e.Prev()
		b := e.Value.(*Blob)
		if !b.ExpiresAt.IsZero() && now.After(b.ExpiresAt) {
			s.removeElementLocked(e)
		}
		e = prev
	}
}

func (s *storeCore) evictToBudgetLocked() {
	newest := s.lru.Front()
	for s.usedBytes > s.cfg.MaxMemoryBytes {
		victim := s.findOldestByTierLocked(false, newest)
		if victim == nil {
			break
		}
		s.removeElementLocked(victim)
	}
	if s.cfg.MaxDiskBytes > 0 {
		for s.usedDiskBytes > s.cfg.MaxDiskBytes {
			victim := s.findOldestByTierLocked(true, newest)
			if victim == nil {
				break
			}
			s.removeElementLocked(victim)
		}
	}
}

func (s *storeCore) findOldestByTierLocked(onDisk bool, exclude *list.Element) *list.Element {
	for e := s.lru.Back(); e != nil; e = e.Prev() {
		if e == exclude {
			continue
		}
		if e.Value.(*Blob).OnDisk == onDisk {
			return e
		}
	}
	return nil
}

// removeElementLocked unlinks e. A spilled file is queued in pendingRemovals and deleted
// by unlock once mu is released.
func (s *storeCore) removeElementLocked(e *list.Element) {
	b := e.Value.(*Blob)
	delete(s.items, b.ID)
	if b.OnDisk {
		if b.DiskPath != "" {
			s.pendingRemovals = append(s.pendingRemovals, b.DiskPath)
		}
		s.diskBlobs--
		if s.diskBlobs < 0 {
			s.diskBlobs = 0
		}
		s.usedDiskBytes -= int64(b.SizeBytes)
		if s.usedDiskBytes < 0 {
			s.usedDiskBytes = 0
		}
	} else {
		s.usedBytes -= int64(b.SizeBytes)
		if s.usedBytes < 0 {
			s.usedBytes = 0
		}
	}
	s.lru.Remove(e)
}

// StripRefPrefix extracts the bare handle ID (without prefix or #selector) from a cell-ref URI.
func StripRefPrefix(ref string) string {
	if len(ref) > len(RefPrefix) && ref[:len(RefPrefix)] == RefPrefix {
		ref = ref[len(RefPrefix):]
	}
	for i := 0; i < len(ref); i++ {
		if ref[i] == '#' {
			return ref[:i]
		}
	}
	return ref
}

func generateRefID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("ref-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
