package dataplane

import (
	"bytes"
	"encoding/json"
	"fmt"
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
// targetInputSchema is optionally consulted so handles targeting `array`/`object`/`number`/`boolean`
// JSON Schema fields are injected as native JSON values rather than escaped strings.
func ResolveArguments(store *Store, rawArgs json.RawMessage, targetInputSchema any) (json.RawMessage, int, error) {
	if store == nil || len(rawArgs) == 0 || !bytes.Contains(rawArgs, []byte(RefPrefix)) {
		return rawArgs, 0, nil
	}

	var root any
	if err := json.Unmarshal(rawArgs, &root); err != nil {
		return rawArgs, 0, nil
	}

	propSchemas := extractSchemaProperties(targetInputSchema)
	resolvedBytes := 0
	resolvedRoot, err := resolveNode(store, root, "", propSchemas, &resolvedBytes)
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

func resolveNode(store *Store, node any, propName string, propSchemas map[string]string, resolvedBytes *int) (any, error) {
	switch v := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, child := range v {
			r, err := resolveNode(store, child, k, propSchemas, resolvedBytes)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil

	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			r, err := resolveNode(store, child, "", propSchemas, resolvedBytes)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil

	case string:
		// Case 1: Exact handle reference ("cell-ref://<id>[#selector]")
		if strings.HasPrefix(v, RefPrefix) && !strings.ContainsAny(v, " \t\n\r") {
			data, err := ResolveHandleBytes(store, v)
			if err != nil {
				return nil, err
			}
			*resolvedBytes += len(data)
			expectedType := propSchemas[propName]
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
				data, err := ResolveHandleBytes(store, sub[1])
				if err != nil {
					resolveErr = err
					return match
				}
				*resolvedBytes += len(data)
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
	id, selector, hasSelector := splitRefURI(refURI)
	blob, ok := store.Get(id)
	if !ok {
		return nil, fmt.Errorf("zero-copy handle %q not found or expired", refURI)
	}
	if !hasSelector || selector == "" {
		return blob.Data, nil
	}
	return ApplySelector(blob.Data, selector)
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
		// If target schema is untyped/any, prefer native JSON for JSON arrays/objects so
		// structured tools receive structured inputs, otherwise return string.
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

func extractSchemaProperties(schema any) map[string]string {
	out := make(map[string]string)
	if schema == nil {
		return out
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return out
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return out
	}
	props, ok := root["properties"].(map[string]any)
	if !ok {
		return out
	}
	for k, v := range props {
		if pm, ok := v.(map[string]any); ok {
			if t, ok := pm["type"].(string); ok {
				out[k] = t
			}
		}
	}
	return out
}
