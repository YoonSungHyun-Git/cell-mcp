package dataplane

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var inlineRefRe = regexp.MustCompile(`\{\{(cell-ref://[a-zA-Z0-9._-]+(?:#[^}\s]+)?)\}\}`)

// ResolveArguments recursively inspects raw JSON tool arguments, resolves any
// `cell-ref://<id>[#selector]` handles or `{{cell-ref://...}}` templates directly from
// the Zero-Copy Data Plane Store, and returns the materialized JSON arguments along with
// total bytes transferred zero-copy.
//
// targetInputSchema is traversed recursively alongside the argument tree so handles
// targeting nested `array`/`object`/`number`/`boolean` fields (including `anyOf`/`oneOf`)
// are injected as native JSON values rather than escaped strings.
func ResolveArguments(store *Store, rawArgs json.RawMessage, targetInputSchema any) (json.RawMessage, int, error) {
	if store == nil || len(rawArgs) == 0 || !bytes.Contains(rawArgs, []byte(RefPrefix)) {
		return rawArgs, 0, nil
	}

	var root any
	if err := json.Unmarshal(rawArgs, &root); err != nil {
		return rawArgs, 0, nil
	}

	schemaRoot := parseSchemaNode(targetInputSchema)
	resolvedBytes := 0
	budget := &resolveBudget{limit: store.MaxResolveBytes(), used: &resolvedBytes}
	resolvedRoot, err := resolveNode(store, root, schemaRoot, budget)
	if err != nil {
		return nil, 0, err
	}

	out, err := json.Marshal(resolvedRoot)
	if err != nil {
		return nil, 0, fmt.Errorf("marshaling resolved arguments: %w", err)
	}
	if resolvedBytes > 0 {
		store.RecordZeroCopyTransfer(resolvedBytes)
	}
	return out, resolvedBytes, nil
}

// ErrResolveLimit is returned when the handles in one set of tool arguments resolve to more
// bytes than Store.MaxResolveBytes allows.
var ErrResolveLimit = errors.New("resolved cell-ref data exceeds the per-call limit")

// resolveBudget tracks bytes materialized by one ResolveArguments call against its limit.
type resolveBudget struct {
	limit int64
	used  *int
}

// remaining returns how many more bytes may be resolved.
func (b *resolveBudget) remaining() int64 { return b.limit - int64(*b.used) }

// take charges n resolved bytes, failing once the total passes the limit.
func (b *resolveBudget) take(refURI string, n int) error {
	if int64(*b.used)+int64(n) > b.limit {
		return fmt.Errorf("%w: resolving %q would bring this call to %d bytes (max_resolve %d bytes)",
			ErrResolveLimit, refURI, int64(*b.used)+int64(n), b.limit)
	}
	*b.used += n
	return nil
}

func resolveNode(store *Store, node any, schema map[string]any, resolvedBytes *resolveBudget) (any, error) {
	switch v := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, child := range v {
			childSchema := lookupPropertySchema(schema, k)
			r, err := resolveNode(store, child, childSchema, resolvedBytes)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil

	case []any:
		itemSchema := lookupItemsSchema(schema)
		out := make([]any, len(v))
		for i, child := range v {
			r, err := resolveNode(store, child, itemSchema, resolvedBytes)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil

	case string:
		// Case 1: Exact handle reference ("cell-ref://<id>[#selector]")
		if strings.HasPrefix(v, RefPrefix) && !strings.ContainsAny(v, " \t\n\r") {
			data, format, err := resolveHandleWithFormat(store, v, resolvedBytes.remaining())
			if err != nil {
				return nil, err
			}
			if err := resolvedBytes.take(v, len(data)); err != nil {
				return nil, err
			}
			if format == FormatBinary {
				return base64.StdEncoding.EncodeToString(data), nil
			}
			expectedType := inferSchemaType(schema)
			return coerceResolvedValue(data, expectedType), nil
		}

		// Case 2: Template interpolation inside a larger string ("Report:\n{{cell-ref://...}}")
		if strings.Contains(v, "{{"+RefPrefix) {
			var resolveErr error
			replaced := inlineRefRe.ReplaceAllStringFunc(v, func(match string) string {
				if resolveErr != nil {
					return match
				}
				sub := inlineRefRe.FindStringSubmatch(match)
				if len(sub) < 2 {
					return match
				}
				data, format, err := resolveHandleWithFormat(store, sub[1], resolvedBytes.remaining())
				if err != nil {
					resolveErr = err
					return match
				}
				if err := resolvedBytes.take(sub[1], len(data)); err != nil {
					resolveErr = err
					return match
				}
				if format == FormatBinary {
					return base64.StdEncoding.EncodeToString(data)
				}
				return string(data)
			})
			if resolveErr != nil {
				return nil, resolveErr
			}
			return replaced, nil
		}
		return v, nil

	default:
		return v, nil
	}
}

// ResolveHandleBytes fetches the payload for `cell-ref://<id>[#selector]` and applies
// any optional fragment selector (`#$.path[0:10]`, `#lines:1-50`).
func ResolveHandleBytes(store *Store, refURI string) ([]byte, error) {
	// Inspect and transform read one stored blob, which the store already bounds.
	data, _, err := resolveHandleWithFormat(store, refURI, math.MaxInt64)
	return data, err
}

// resolveHandleWithFormat reads a handle (applying its selector). A handle without a selector
// that is larger than maxBytes is refused before its payload is read.
func resolveHandleWithFormat(store *Store, refURI string, maxBytes int64) ([]byte, Format, error) {
	id, selector, hasSelector := splitRefURI(refURI)
	blob, ok := store.Get(id)
	if !ok {
		return nil, "", fmt.Errorf("zero-copy handle %q not found or expired", refURI)
	}
	if (!hasSelector || selector == "") && int64(blob.SizeBytes) > maxBytes {
		return nil, "", fmt.Errorf("%w: handle %q is %d bytes and only %d bytes remain in this call",
			ErrResolveLimit, refURI, blob.SizeBytes, max(maxBytes, 0))
	}
	raw, err := blob.ReadBytes()
	if err != nil {
		return nil, "", fmt.Errorf("reading zero-copy handle %q: %w", refURI, err)
	}
	if !hasSelector || selector == "" {
		return raw, blob.Format, nil
	}
	selected, err := ApplySelector(raw, selector)
	return selected, blob.Format, err
}

func splitRefURI(refURI string) (id, selector string, hasSelector bool) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(refURI), RefPrefix)
	id, selector, hasSelector = strings.Cut(trimmed, "#")
	return id, selector, hasSelector
}

// ApplySelector evaluates lightweight JSON path/slice selectors (`$.field.sub[0:10]`, `[0]`)
// or text line slices (`lines:1-50`) directly on raw bytes.
func ApplySelector(raw []byte, selector string) ([]byte, error) {
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return raw, nil
	}

	// Line slice selector: lines:1-50 (1-based inclusive)
	if after, ok := strings.CutPrefix(sel, "lines:"); ok {
		return sliceLines(raw, after)
	}

	// JSON path / index / slice selector (e.g. "$.items[0:5]", "$.meta.total", "[0:10]")
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("selector %q requires valid JSON payload: %w", selector, err)
	}
	cur, err := evalJSONSelector(root, sel)
	if err != nil {
		return nil, err
	}
	if s, ok := cur.(string); ok {
		return []byte(s), nil
	}
	return json.Marshal(cur)
}

func sliceLines(raw []byte, spec string) ([]byte, error) {
	startStr, endStr, hasDash := strings.Cut(spec, "-")
	start, err := strconv.Atoi(strings.TrimSpace(startStr))
	if err != nil || start < 1 {
		return nil, fmt.Errorf("invalid line selector %q", spec)
	}
	lines := bytes.Split(raw, []byte("\n"))
	end := start
	if hasDash {
		if strings.TrimSpace(endStr) == "" {
			end = len(lines)
		} else {
			end, err = strconv.Atoi(strings.TrimSpace(endStr))
			if err != nil || end < start {
				return nil, fmt.Errorf("invalid line selector %q", spec)
			}
		}
	}
	if start > len(lines) {
		return nil, nil
	}
	if end > len(lines) {
		end = len(lines)
	}
	return bytes.Join(lines[start-1:end], []byte("\n")), nil
}

func evalJSONSelector(root any, sel string) (any, error) {
	s := strings.TrimPrefix(sel, "$")
	s = strings.TrimPrefix(s, ".")
	if s == "" {
		return root, nil
	}

	cur := root
	i := 0
	for i < len(s) {
		switch s[i] {
		case '.':
			i++
		case '[':
			closeIdx := strings.IndexByte(s[i:], ']')
			if closeIdx < 0 {
				return nil, fmt.Errorf("unclosed '[' in selector %q", sel)
			}
			expr := strings.TrimSpace(s[i+1 : i+closeIdx])
			i += closeIdx + 1

			arr, ok := cur.([]any)
			if !ok {
				return nil, fmt.Errorf("cannot index non-array with [%s] in selector %q", expr, sel)
			}
			next, err := applyArrayExpr(arr, expr)
			if err != nil {
				return nil, err
			}
			cur = next
		default:
			start := i
			for i < len(s) && s[i] != '.' && s[i] != '[' {
				i++
			}
			field := s[start:i]
			obj, ok := cur.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("cannot access field %q on non-object in selector %q", field, sel)
			}
			val, exists := obj[field]
			if !exists {
				return nil, fmt.Errorf("field %q not found in selector %q", field, sel)
			}
			cur = val
		}
	}
	return cur, nil
}

func applyArrayExpr(arr []any, expr string) (any, error) {
	if startStr, endStr, isSlice := strings.Cut(expr, ":"); isSlice {
		start := 0
		end := len(arr)
		var err error
		if strings.TrimSpace(startStr) != "" {
			start, err = strconv.Atoi(strings.TrimSpace(startStr))
			if err != nil {
				return nil, fmt.Errorf("invalid slice start %q", startStr)
			}
		}
		if strings.TrimSpace(endStr) != "" {
			end, err = strconv.Atoi(strings.TrimSpace(endStr))
			if err != nil {
				return nil, fmt.Errorf("invalid slice end %q", endStr)
			}
		}
		if start < 0 {
			start = 0
		}
		if end > len(arr) {
			end = len(arr)
		}
		if start > end {
			return []any{}, nil
		}
		return arr[start:end], nil
	}

	idx, err := strconv.Atoi(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid array index %q", expr)
	}
	if idx < 0 {
		idx = len(arr) + idx
	}
	if idx < 0 || idx >= len(arr) {
		return nil, fmt.Errorf("array index %d out of bounds (len=%d)", idx, len(arr))
	}
	return arr[idx], nil
}

func coerceResolvedValue(data []byte, expectedSchemaType string) any {
	switch expectedSchemaType {
	case "array", "object", "number", "integer", "boolean":
		var parsed any
		if err := json.Unmarshal(data, &parsed); err == nil {
			return parsed
		}
	case "string":
		return string(data)
	default:
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) > 0 && (trimmed[0] == '[' || trimmed[0] == '{') {
			var parsed any
			if err := json.Unmarshal(trimmed, &parsed); err == nil {
				return parsed
			}
		}
	}
	return string(data)
}

func parseSchemaNode(schema any) map[string]any {
	if schema == nil {
		return nil
	}
	if m, ok := schema.(map[string]any); ok {
		return m
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil
	}
	return root
}

func lookupPropertySchema(schema map[string]any, prop string) map[string]any {
	if schema == nil {
		return nil
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		if sub, ok := props[prop].(map[string]any); ok {
			return sub
		}
	}
	if add, ok := schema["additionalProperties"].(map[string]any); ok {
		return add
	}
	// Check anyOf / oneOf composite branches.
	for _, key := range []string{"anyOf", "oneOf"} {
		if branches, ok := schema[key].([]any); ok {
			for _, b := range branches {
				if bm, ok := b.(map[string]any); ok {
					if found := lookupPropertySchema(bm, prop); found != nil {
						return found
					}
				}
			}
		}
	}
	return nil
}

func lookupItemsSchema(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	if items, ok := schema["items"].(map[string]any); ok {
		return items
	}
	return nil
}

func inferSchemaType(schema map[string]any) string {
	if schema == nil {
		return ""
	}
	if t, ok := schema["type"].(string); ok && t != "" {
		return t
	}
	// Support JSON Schema type arrays like ["array", "null"].
	if arr, ok := schema["type"].([]any); ok {
		for _, item := range arr {
			if s, ok := item.(string); ok && s != "" && s != "null" {
				return s
			}
		}
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if branches, ok := schema[key].([]any); ok {
			for _, b := range branches {
				if bm, ok := b.(map[string]any); ok {
					if t := inferSchemaType(bm); t != "" && t != "null" {
						return t
					}
				}
			}
		}
	}
	return ""
}
