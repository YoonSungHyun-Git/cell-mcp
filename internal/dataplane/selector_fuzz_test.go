package dataplane_test

import (
	"bytes"
	"testing"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/dataplane"
)

// FuzzApplySelector evaluates arbitrary (LLM-authored) selectors against arbitrary
// payloads. It must never panic, and an empty selector must return the payload as-is.
func FuzzApplySelector(f *testing.F) {
	jsonDoc := []byte(`{"items":[{"id":1},{"id":2},{"id":3}],"meta":{"total":3,"name":"x"}}`)
	array := []byte(`[0,1,2,3,4,5,6,7,8,9]`)
	text := []byte("line1\nline2\nline3\nline4")
	for _, s := range []struct {
		raw []byte
		sel string
	}{
		{jsonDoc, "$.items[0:2]"},
		{jsonDoc, "$.meta.total"},
		{jsonDoc, "$.meta.name"},
		{jsonDoc, "$.items[-1].id"},
		{jsonDoc, "$.items[5]"},
		{jsonDoc, "$.items[:]"},
		{jsonDoc, "$.items["},
		{jsonDoc, "$..meta"},
		{jsonDoc, "$"},
		{array, "$[0:5]"},
		{array, "[3]"},
		{array, "[-11]"},
		{array, "[9:2]"},
		{array, "[a:b]"},
		{text, "lines:1-2"},
		{text, "lines:3-"},
		{text, "lines:9"},
		{text, "lines:0"},
		{text, "lines:2-1"},
		{text, ""},
		{[]byte("not json"), "$.x"},
	} {
		f.Add(s.raw, s.sel)
	}

	f.Fuzz(func(t *testing.T, raw []byte, selector string) {
		out, err := dataplane.ApplySelector(raw, selector)
		if err != nil {
			return
		}
		if len(bytes.TrimSpace([]byte(selector))) == 0 && !bytes.Equal(out, raw) {
			t.Fatalf("empty selector changed payload: got %q want %q", out, raw)
		}
	})
}
