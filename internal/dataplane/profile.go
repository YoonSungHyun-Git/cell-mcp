package dataplane

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Profile holds the compact structural description extracted from a large tool payload.
type Profile struct {
	Format  Format   `json:"format"`
	Summary string   `json:"summary"`
	Columns []string `json:"columns,omitempty"`
	Count   int      `json:"count,omitempty"`
	Preview string   `json:"preview"`
}

// ProfilePayload analyzes raw bytes (JSON array, JSON object, CSV, or plain text/logs)
// and generates a compact structural summary + bounded preview for the LLM.
func ProfilePayload(raw []byte) Profile {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Profile{Format: FormatText, Summary: "empty payload"}
	}

	if trimmed[0] == '[' {
		var arr []any
		if err := json.Unmarshal(trimmed, &arr); err == nil {
			return profileJSONArray(arr)
		}
	}
	if trimmed[0] == '{' {
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			return profileJSONObject(obj)
		}
	}

	if p, ok := tryProfileCSV(trimmed); ok {
		return p
	}

	return profilePlainText(trimmed)
}

// BuildHandleCard formats the compact Handle Envelope returned to the LLM in place of a
// huge raw tool output.
func BuildHandleCard(blob *Blob, prof Profile) string {
	cardObj := map[string]any{
		"_cell_zero_copy_handle": true,
		"ref":                    blob.URI,
		"source_tool":            blob.SourceTool,
		"format":                 blob.Format,
		"mime_type":              blob.MIMEType,
		"size_bytes":             blob.SizeBytes,
		"sha256_prefix":          blob.SHA256[:12],
		"summary":                prof.Summary,
		"preview":                prof.Preview,
		"usage": fmt.Sprintf(
			"Pass %q directly as an argument to any downstream tool for zero-copy transfer (0%% hallucination), "+
				"or use selectors (%s#$.field / %s#lines:1-50), cell__ref_inspect, cell__ref_transform, or cell__ref_pipe.",
			blob.URI, blob.URI, blob.URI,
		),
	}
	if blob.OnDisk {
		cardObj["storage"] = "disk"
	}
	if len(prof.Columns) > 0 {
		cardObj["fields"] = prof.Columns
	}
	if prof.Count > 0 {
		cardObj["item_count"] = prof.Count
	}
	raw, err := json.MarshalIndent(cardObj, "", "  ")
	if err != nil {
		return fmt.Sprintf("[Zero-Copy Handle: %s | %d bytes | %s]", blob.URI, blob.SizeBytes, prof.Summary)
	}
	return string(raw)
}

func profileJSONArray(arr []any) Profile {
	p := Profile{
		Format: FormatJSONArray,
		Count:  len(arr),
	}

	// Infer field names if elements are JSON objects.
	colSet := make(map[string]struct{})
	sampleLimit := minInt(len(arr), 20)
	for i := 0; i < sampleLimit; i++ {
		if m, ok := arr[i].(map[string]any); ok {
			for k := range m {
				colSet[k] = struct{}{}
			}
		}
	}
	for k := range colSet {
		p.Columns = append(p.Columns, k)
	}
	slices.Sort(p.Columns)
	if len(p.Columns) > 20 {
		p.Columns = p.Columns[:20]
	}

	previewCount := minInt(len(arr), 2)
	previewBytes, _ := json.Marshal(arr[:previewCount])
	p.Preview = truncateString(string(previewBytes), 450)

	if len(p.Columns) > 0 {
		p.Summary = fmt.Sprintf("JSON array of %d objects with fields [%s]", len(arr), strings.Join(p.Columns, ", "))
	} else {
		p.Summary = fmt.Sprintf("JSON array of %d items", len(arr))
	}
	return p
}

func profileJSONObject(obj map[string]any) Profile {
	keys := make([]string, 0, len(obj))
	var keyNotes []string
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for i, k := range keys {
		if i >= 15 {
			keyNotes = append(keyNotes, fmt.Sprintf("...+%d more", len(keys)-15))
			break
		}
		switch v := obj[k].(type) {
		case []any:
			keyNotes = append(keyNotes, fmt.Sprintf("%s[%d]", k, len(v)))
		case map[string]any:
			keyNotes = append(keyNotes, fmt.Sprintf("%s{%d}", k, len(v)))
		case string:
			keyNotes = append(keyNotes, fmt.Sprintf("%s(str:%dB)", k, len(v)))
		default:
			keyNotes = append(keyNotes, k)
		}
	}

	previewBytes, _ := json.Marshal(obj)
	return Profile{
		Format:  FormatJSONObject,
		Count:   len(obj),
		Columns: keys[:minInt(len(keys), 20)],
		Summary: fmt.Sprintf("JSON object with %d top-level keys: %s", len(obj), strings.Join(keyNotes, ", ")),
		Preview: truncateString(string(previewBytes), 450),
	}
}

func tryProfileCSV(raw []byte) (Profile, bool) {
	// Quick heuristic: must have at least 3 lines with consistent comma count >= 2.
	lines := bytes.Split(raw, []byte("\n"))
	if len(lines) < 3 {
		return Profile{}, false
	}
	r := csv.NewReader(bytes.NewReader(raw))
	r.FieldsPerRecord = -1
	header, err := r.Read()
	if err != nil || len(header) < 2 || len(header) > 100 {
		return Profile{}, false
	}
	row1, err := r.Read()
	if err != nil || len(row1) != len(header) {
		return Profile{}, false
	}
	rowCount := 1
	for {
		rec, err := r.Read()
		if err != nil {
			break
		}
		if len(rec) > 0 {
			rowCount++
		}
	}
	if rowCount < 2 {
		return Profile{}, false
	}
	cols := make([]string, len(header))
	for i, c := range header {
		cols[i] = strings.TrimSpace(c)
	}
	previewLines := lines[:minInt(len(lines), 3)]
	preview := truncateString(string(bytes.Join(previewLines, []byte("\n"))), 450)
	return Profile{
		Format:  FormatCSV,
		Count:   rowCount,
		Columns: cols[:minInt(len(cols), 20)],
		Summary: fmt.Sprintf("CSV table with %d rows and %d columns [%s]", rowCount, len(cols), strings.Join(cols[:minInt(len(cols), 10)], ", ")),
		Preview: preview,
	}, true
}

func profilePlainText(raw []byte) Profile {
	lines := bytes.Split(raw, []byte("\n"))
	head := truncateString(string(raw), 320)
	tail := ""
	if len(raw) > 450 {
		tail = " ... " + string(raw[len(raw)-120:])
	}
	return Profile{
		Format:  FormatText,
		Count:   len(lines),
		Summary: fmt.Sprintf("Text payload (%d lines, %d bytes)", len(lines), len(raw)),
		Preview: head + tail,
	}
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "...(truncated)"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
