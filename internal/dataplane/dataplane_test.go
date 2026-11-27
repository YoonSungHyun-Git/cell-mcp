package dataplane_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cell-mcp/cell-mcp/internal/dataplane"
)

func TestStoreProfileAndLRUEviction(t *testing.T) {
	store := dataplane.NewStore(dataplane.StoreConfig{
		Enabled:        true,
		ThresholdBytes: 128,
		MaxMemoryBytes: 512,
		DefaultTTL:     time.Minute,
	})

	rows := `[{"id":1,"region":"KR","rev":500},{"id":2,"region":"US","rev":300},{"id":3,"region":"KR","rev":900}]`
	b1 := store.Put("db__query", []byte(rows), "application/json")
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
	b2 := store.Put("fs__read", []byte(big), "text/plain")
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
	blob := store.Put("src__fetch", []byte(payload), "application/json")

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
	blob := store.Put("warehouse__sales", []byte(rows), "application/json")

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
