package dataplane_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/dataplane"
)

func TestStoreProfileAndLRUEviction(t *testing.T) {
	store := dataplane.NewStore(dataplane.StoreConfig{
		Enabled:        true,
		ThresholdBytes: 128,
		MaxMemoryBytes: 512,
		DefaultTTL:     time.Minute,
	})

	rows := `[{"id":1,"region":"KR","rev":500},{"id":2,"region":"US","rev":300},{"id":3,"region":"KR","rev":900}]`
	b1 := put(t)(store.Put("db__query", []byte(rows), "application/json"))
	if b1.Format != dataplane.FormatJSONArray {
		t.Fatalf("format = %s, want json_array", b1.Format)
	}
	prof := dataplane.ProfilePayload(b1.Data)
	card := dataplane.BuildHandleCard(b1, prof)
	if !strings.Contains(card, b1.URI) || !strings.Contains(card, "region") {
		t.Fatalf("unexpected handle card: %s", card)
	}

	// Push large blob that exceeds MaxMemoryBytes -> b1 should be evicted by LRU.
	big := strings.Repeat("x", 480)
	b2 := put(t)(store.Put("fs__read", []byte(big), "text/plain"))
	if _, ok := store.Get(b1.ID); ok {
		t.Fatal("expected oldest blob b1 to be LRU-evicted")
	}
	if got, ok := store.Get(b2.URI); !ok || got.SizeBytes != 480 {
		t.Fatalf("expected b2 to remain in store, ok=%v", ok)
	}
}

func TestSchemaAwareResolveAndSelectors(t *testing.T) {
	store := dataplane.NewStore(dataplane.StoreConfig{Enabled: true})

	payload := `{"meta":{"total":3},"items":[{"name":"a","v":10},{"name":"b","v":20},{"name":"c","v":30}]}`
	blob := put(t)(store.Put("src__fetch", []byte(payload), "application/json"))

	// Target schema expects `rows` as native JSON array and `summary_text` as string.
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"rows":         map[string]any{"type": "array"},
			"summary_text": map[string]any{"type": "string"},
		},
	}

	rawArgs := json.RawMessage(`{
		"rows": "` + blob.URI + `#$.items[0:2]",
		"summary_text": "Count={{` + blob.URI + `#$.meta.total}}"
	}`)

	resolved, bytesMoved, err := dataplane.ResolveArguments(store, rawArgs, schema)
	if err != nil {
		t.Fatalf("ResolveArguments: %v", err)
	}
	if bytesMoved == 0 {
		t.Fatal("expected non-zero zero-copy bytes transferred")
	}

	var parsed struct {
		Rows        []map[string]any `json:"rows"`
		SummaryText string           `json:"summary_text"`
	}
	if err := json.Unmarshal(resolved, &parsed); err != nil {
		t.Fatalf("unmarshal resolved args: %v (raw=%s)", err, string(resolved))
	}
	if len(parsed.Rows) != 2 || parsed.Rows[1]["name"] != "b" {
		t.Fatalf("unexpected resolved rows: %+v", parsed.Rows)
	}
	if parsed.SummaryText != "Count=3" {
		t.Fatalf("summary_text = %q, want Count=3", parsed.SummaryText)
	}
}

func TestInspectAndTransformZeroTokenOperators(t *testing.T) {
	store := dataplane.NewStore(dataplane.StoreConfig{Enabled: true})

	rows := `[
		{"id":1,"region":"KR","rev":100},
		{"id":2,"region":"US","rev":800},
		{"id":3,"region":"KR","rev":950},
		{"id":4,"region":"KR","rev":450}
	]`
	blob := put(t)(store.Put("warehouse__sales", []byte(rows), "application/json"))

	// Transform: filter region == KR, sort rev DESC, project [id, rev], limit 2.
	trRes, err := dataplane.Transform(store, dataplane.TransformRequest{
		Ref:          blob.URI,
		FilterField:  "region",
		FilterOp:     "eq",
		FilterValue:  "KR",
		SelectFields: []string{"id", "rev"},
		SortBy:       "rev",
		Desc:         true,
		Limit:        2,
	})
	if err != nil {
		t.Fatalf("Transform: %v", err)
	}
	if trRes.InputCount != 4 || trRes.OutputCount != 2 {
		t.Fatalf("unexpected counts: %+v", trRes)
	}
	var out []map[string]any
	if err := json.Unmarshal(trRes.Data, &out); err != nil {
		t.Fatalf("unmarshal transform data: %v", err)
	}
	if out[0]["id"].(float64) != 3 || out[1]["id"].(float64) != 4 {
		t.Fatalf("unexpected sorted top-2 KR rows: %+v", out)
	}
	if _, hasRegion := out[0]["region"]; hasRegion {
		t.Fatal("expected projection to omit unselected 'region' field")
	}

	// Inspect with grep regex.
	insRes, err := dataplane.Inspect(store, dataplane.InspectRequest{
		Ref:  blob.URI,
		Grep: `"US"`,
	})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if insRes.TotalItems != 1 || insRes.Returned != 1 {
		t.Fatalf("unexpected grep inspect result: %+v", insRes)
	}
}

func TestNestedSchemaAndCompositeResolve(t *testing.T) {
	store := dataplane.NewStore(dataplane.StoreConfig{Enabled: true})
	blob := put(t)(store.Put("src__rows", []byte(`[{"id":1},{"id":2}]`), "application/json"))

	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"payload": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"rows": map[string]any{
						"anyOf": []any{
							map[string]any{"type": "null"},
							map[string]any{"type": "array"},
						},
					},
					"raw_text": map[string]any{
						"type": []any{"string", "null"},
					},
				},
			},
		},
	}

	rawArgs := json.RawMessage(`{"payload":{"rows":"` + blob.URI + `","raw_text":"` + blob.URI + `"}}`)
	resolved, _, err := dataplane.ResolveArguments(store, rawArgs, schema)
	if err != nil {
		t.Fatalf("ResolveArguments nested: %v", err)
	}

	var out struct {
		Payload struct {
			Rows    []map[string]any `json:"rows"`
			RawText string           `json:"raw_text"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(resolved, &out); err != nil {
		t.Fatalf("unmarshal nested resolved args: %v (raw=%s)", err, string(resolved))
	}
	if len(out.Payload.Rows) != 2 || out.Payload.Rows[1]["id"].(float64) != 2 {
		t.Fatalf("unexpected nested rows: %+v", out.Payload.Rows)
	}
	if out.Payload.RawText != `[{"id":1},{"id":2}]` {
		t.Fatalf("unexpected nested raw_text: %q", out.Payload.RawText)
	}
}

func TestBinaryPutAndBase64Resolve(t *testing.T) {
	store := dataplane.NewStore(dataplane.StoreConfig{Enabled: true})
	rawBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01, 0x02, 0xff}

	blob, prof := putProfile(t)(store.PutBinary("cam__snap", rawBytes, "image/png"))
	if blob.Format != dataplane.FormatBinary || prof.Format != dataplane.FormatBinary {
		t.Fatalf("expected binary format, got blob=%s prof=%s", blob.Format, prof.Format)
	}

	rawArgs := json.RawMessage(`{"image_b64":"` + blob.URI + `"}`)
	resolved, _, err := dataplane.ResolveArguments(store, rawArgs, map[string]any{
		"type":       "object",
		"properties": map[string]any{"image_b64": map[string]any{"type": "string"}},
	})
	if err != nil {
		t.Fatalf("ResolveArguments binary: %v", err)
	}

	var out struct {
		ImageB64 string `json:"image_b64"`
	}
	if err := json.Unmarshal(resolved, &out); err != nil {
		t.Fatalf("unmarshal binary args: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(out.ImageB64)
	if err != nil {
		t.Fatalf("decode base64: %v", err)
	}
	if !bytes.Equal(decoded, rawBytes) {
		t.Fatalf("binary mismatch: got %x want %x", decoded, rawBytes)
	}
}

func TestDiskSpillReadDeleteAndClose(t *testing.T) {
	spillDir := t.TempDir()
	store := dataplane.NewStore(dataplane.StoreConfig{
		Enabled:        true,
		ThresholdBytes: 64,
		DiskSpillBytes: 128,
		SpillDir:       spillDir,
		DefaultTTL:     time.Minute,
	})

	payload := []byte(`[{"msg":"` + strings.Repeat("A", 300) + `"}]`)
	blob1, _ := putProfile(t)(store.PutWithProfile("src__big1", payload, "application/json"))
	if !blob1.OnDisk || blob1.DiskPath == "" || len(blob1.Data) != 0 {
		t.Fatalf("expected blob1 spilled to disk with empty RAM slice, got onDisk=%v path=%q ramLen=%d",
			blob1.OnDisk, blob1.DiskPath, len(blob1.Data))
	}
	if _, err := os.Stat(blob1.DiskPath); err != nil {
		t.Fatalf("expected spill file to exist on disk: %v", err)
	}
	if stats := store.Stats(); stats.DiskBlobs != 1 || stats.UsedBytes != 0 {
		t.Fatalf("unexpected stats for disk blob: %+v", stats)
	}

	gotBytes, err := blob1.ReadBytes()
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("ReadBytes mismatch: err=%v len=%d", err, len(gotBytes))
	}

	// ResolveArguments should seamlessly read from disk.
	resolved, _, err := dataplane.ResolveArguments(store, json.RawMessage(`{"rows":"`+blob1.URI+`"}`), map[string]any{
		"type":       "object",
		"properties": map[string]any{"rows": map[string]any{"type": "array"}},
	})
	if err != nil || !strings.Contains(string(resolved), strings.Repeat("A", 300)) {
		t.Fatalf("ResolveArguments on disk blob failed: err=%v out=%s", err, string(resolved))
	}

	// Delete must remove the spill file from disk.
	path1 := blob1.DiskPath
	if !store.Delete(blob1.ID) {
		t.Fatal("expected Delete(blob1) to return true")
	}
	if _, err := os.Stat(path1); !os.IsNotExist(err) {
		t.Fatalf("expected spill file %q to be deleted, stat err=%v", path1, err)
	}

	// Close must clean up remaining disk blobs.
	blob2, _ := putProfile(t)(store.PutWithProfile("src__big2", payload, "application/json"))
	path2 := blob2.DiskPath
	store.Close()
	if _, err := os.Stat(path2); !os.IsNotExist(err) {
		t.Fatalf("expected Close() to remove spill file %q, stat err=%v", path2, err)
	}
}

func TestDiskQuotaEvictionAndBackgroundTTLReaper(t *testing.T) {
	spillDir := t.TempDir()
	store := dataplane.NewStore(dataplane.StoreConfig{
		Enabled:        true,
		ThresholdBytes: 32,
		DiskSpillBytes: 100,
		MaxDiskBytes:   350, // Can hold at most 1~2 disk blobs of ~200B each.
		SpillDir:       spillDir,
		DefaultTTL:     120 * time.Millisecond,
		ReapInterval:   25 * time.Millisecond,
	})
	defer store.Close()

	chunk := []byte(`{"pad":"` + strings.Repeat("Z", 180) + `"}`) // ~192 bytes (>100B disk spill)
	b1, _ := putProfile(t)(store.PutWithProfile("src__d1", chunk, "application/json"))
	b2, _ := putProfile(t)(store.PutWithProfile("src__d2", chunk, "application/json"))
	// b1 + b2 (~384B) > MaxDiskBytes (350B) -> b1 must be LRU-evicted and its file deleted!
	if _, ok := store.Get(b1.ID); ok {
		t.Fatal("expected oldest disk blob b1 to be evicted by MaxDiskBytes quota")
	}
	if _, err := os.Stat(b1.DiskPath); !os.IsNotExist(err) {
		t.Fatalf("expected evicted disk blob file %q to be deleted, stat err=%v", b1.DiskPath, err)
	}
	if _, ok := store.Get(b2.ID); !ok {
		t.Fatal("expected newest disk blob b2 to remain active")
	}
	if stats := store.Stats(); stats.UsedDiskBytes != int64(len(chunk)) || stats.MaxDiskBytes != 350 {
		t.Fatalf("unexpected disk quota stats: %+v", stats)
	}

	// Wait for background TTL reaper without calling Put/Get/Stats; temp file must vanish automatically!
	b2Path := b2.DiskPath
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(b2Path); os.IsNotExist(err) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected background TTL reaper to delete expired disk spill file %q", b2Path)
}
