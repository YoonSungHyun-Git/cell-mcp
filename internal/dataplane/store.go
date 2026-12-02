package dataplane

import (
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
)

// Blob represents a raw payload stored in the Zero-Copy Data Plane.
type Blob struct {
	ID         string    `json:"id"`
	URI        string    `json:"uri"`
	SourceTool string    `json:"source_tool"`
	Format     Format    `json:"format"`
	MIMEType   string    `json:"mime_type"`
	SizeBytes  int       `json:"size_bytes"`
	SHA256     string    `json:"sha256"`
	Summary    string    `json:"summary"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Accesses   int64     `json:"accesses"`
	Data       []byte    `json:"-"`
}

// Stats provides live observability metrics for the Zero-Copy Data Plane.
type Stats struct {
	Enabled                 bool   `json:"enabled"`
	ThresholdBytes          int    `json:"threshold_bytes"`
	ActiveBlobs             int    `json:"active_blobs"`
	UsedBytes               int64  `json:"used_bytes"`
	MaxBytes                int64  `json:"max_bytes"`
	TotalBlobsStored        uint64 `json:"total_blobs_stored"`
	TotalBytesSpilled       uint64 `json:"total_bytes_spilled"`
	TotalBytesResolved      uint64 `json:"total_bytes_resolved"`
	TotalZeroCopyTransfers  uint64 `json:"total_zero_copy_transfers"`
	EstimatedTokensSaved    uint64 `json:"estimated_tokens_saved"`
}

// StoreConfig configures memory limits and retention for the Data Plane store.
type StoreConfig struct {
	Enabled        bool
	ThresholdBytes int
	MaxMemoryBytes int64
	DefaultTTL     time.Duration
}

// Store is a thread-safe, memory-bounded LRU + TTL store for Zero-Copy MCP data handles.
type Store struct {
	cfg StoreConfig

	mu        sync.Mutex
	items     map[string]*list.Element
	lru       *list.List // front = most recently used
	usedBytes int64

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
	if cfg.DefaultTTL <= 0 {
		cfg.DefaultTTL = 30 * time.Minute
	}
	return &Store{
		cfg:   cfg,
		items: make(map[string]*list.Element),
		lru:   list.New(),
	}
}

// Enabled reports whether automatic spill-to-handle is enabled.
func (s *Store) Enabled() bool { return s.cfg.Enabled }

// ThresholdBytes returns the payload size threshold above which outputs spill to handles.
func (s *Store) ThresholdBytes() int { return s.cfg.ThresholdBytes }

// Put stores raw bytes, profiles their structure, enforces LRU memory budget, and returns the Blob.
func (s *Store) Put(sourceTool string, raw []byte, mimeType string) *Blob {
	blob, _ := s.PutWithProfile(sourceTool, raw, mimeType)
	return blob
}

// PutWithProfile stores raw bytes and returns both the stored Blob and its computed Profile
// so callers do not have to parse/profile large payloads twice.
func (s *Store) PutWithProfile(sourceTool string, raw []byte, mimeType string) (*Blob, Profile) {
	copied := make([]byte, len(raw))
	copy(copied, raw)

	sum := sha256.Sum256(copied)
	id := generateRefID()
	prof := ProfilePayload(copied)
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

	now := time.Now()
	blob := &Blob{
		ID:         id,
		URI:        RefPrefix + id,
		SourceTool: sourceTool,
		Format:     prof.Format,
		MIMEType:   mimeType,
		SizeBytes:  len(copied),
		SHA256:     hex.EncodeToString(sum[:]),
		Summary:    prof.Summary,
		CreatedAt:  now,
		ExpiresAt:  now.Add(s.cfg.DefaultTTL),
		Data:       copied,
	}

	s.mu.Lock()
	s.evictExpiredLocked(now)
	elem := s.lru.PushFront(blob)
	s.items[id] = elem
	s.usedBytes += int64(blob.SizeBytes)
	s.evictToBudgetLocked()
	s.mu.Unlock()

	s.totalStored.Add(1)
	s.totalSpilled.Add(uint64(len(copied)))
	return blob, prof
}

// Get retrieves a non-expired Blob by ID (or full cell-ref:// URI) and updates LRU recency.
func (s *Store) Get(idOrURI string) (*Blob, bool) {
	id := StripRefPrefix(idOrURI)
	if id == "" {
		return nil, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	elem, ok := s.items[id]
	if !ok {
		return nil, false
	}
	blob := elem.Value.(*Blob)
	if !blob.ExpiresAt.IsZero() && time.Now().After(blob.ExpiresAt) {
		s.removeElementLocked(elem)
		return nil, false
	}
	blob.Accesses++
	s.lru.MoveToFront(elem)
	return blob, true
}

// Delete removes a blob immediately from the store.
func (s *Store) Delete(idOrURI string) bool {
	id := StripRefPrefix(idOrURI)
	s.mu.Lock()
	defer s.mu.Unlock()
	elem, ok := s.items[id]
	if !ok {
		return false
	}
	s.removeElementLocked(elem)
	return true
}

// List returns metadata snapshots (without raw Data) of all live blobs, newest first.
func (s *Store) List() []Blob {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.evictExpiredLocked(time.Now())
	out := make([]Blob, 0, s.lru.Len())
	for e := s.lru.Front(); e != nil; e = e.Next() {
		b := e.Value.(*Blob)
		out = append(out, Blob{
			ID:         b.ID,
			URI:        b.URI,
			SourceTool: b.SourceTool,
			Format:     b.Format,
			MIMEType:   b.MIMEType,
			SizeBytes:  b.SizeBytes,
			SHA256:     b.SHA256,
			Summary:    b.Summary,
			CreatedAt:  b.CreatedAt,
			ExpiresAt:  b.ExpiresAt,
			Accesses:   b.Accesses,
		})
	}
	return out
}

// RecordSpillSavings records the LLM token reduction achieved when spilling rawBytes into cardBytes.
func (s *Store) RecordSpillSavings(rawBytes, cardBytes int) {
	if rawBytes > cardBytes {
		savedBytes := rawBytes - cardBytes
		// Conservative approximation: ~4 bytes per LLM token.
		s.tokensSaved.Add(uint64(savedBytes / 4))
	}
}

// RecordZeroCopyTransfer records a direct handle-to-tool transfer (avoiding LLM output token generation).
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
	s.mu.Unlock()

	return Stats{
		Enabled:                s.cfg.Enabled,
		ThresholdBytes:         s.cfg.ThresholdBytes,
		ActiveBlobs:            active,
		UsedBytes:              used,
		MaxBytes:               s.cfg.MaxMemoryBytes,
		TotalBlobsStored:       s.totalStored.Load(),
		TotalBytesSpilled:      s.totalSpilled.Load(),
		TotalBytesResolved:     s.totalResolved.Load(),
		TotalZeroCopyTransfers: s.totalTransfers.Load(),
		EstimatedTokensSaved:   s.tokensSaved.Load(),
	}
}

func (s *Store) evictExpiredLocked(now time.Time) {
	for e := s.lru.Back(); e != nil; {
		prev := e.Prev()
		b := e.Value.(*Blob)
		if !b.ExpiresAt.IsZero() && now.After(b.ExpiresAt) {
			s.removeElementLocked(e)
		}
		e = prev
	}
}

func (s *Store) evictToBudgetLocked() {
	for s.usedBytes > s.cfg.MaxMemoryBytes && s.lru.Len() > 1 {
		oldest := s.lru.Back()
		if oldest == nil {
			break
		}
		s.removeElementLocked(oldest)
	}
}

func (s *Store) removeElementLocked(e *list.Element) {
	b := e.Value.(*Blob)
	delete(s.items, b.ID)
	s.usedBytes -= int64(b.SizeBytes)
	if s.usedBytes < 0 {
		s.usedBytes = 0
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
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("ref-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
