package dataplane

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// InspectRequest controls paginated/filtered inspection of a stored Zero-Copy handle.
type InspectRequest struct {
	Ref      string `json:"ref"`
	Selector string `json:"selector,omitempty"`
	Grep     string `json:"grep,omitempty"`
	Offset   int    `json:"offset,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

// InspectResult returns a bounded slice/grep view without dumping the entire blob into context.
type InspectResult struct {
	Ref        string `json:"ref"`
	TotalItems int    `json:"total_items"`
	Returned   int    `json:"returned"`
	Offset     int    `json:"offset"`
	Data       any    `json:"data"`
}

// Inspect safely reads a slice, JSON path, or regex-matched subset of a stored handle.
func Inspect(store *Store, req InspectRequest) (*InspectResult, error) {
	if strings.TrimSpace(req.Ref) == "" {
		return nil, fmt.Errorf("ref is required")
	}
	raw, err := ResolveHandleBytes(store, req.Ref)
	if err != nil {
		return nil, err
	}
	if req.Selector != "" {
		raw, err = ApplySelector(raw, req.Selector)
		if err != nil {
			return nil, err
		}
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}

	var grepRe *regexp.Regexp
	if req.Grep != "" {
		grepRe, err = regexp.Compile(req.Grep)
		if err != nil {
			return nil, fmt.Errorf("invalid grep regex %q: %w", req.Grep, err)
		}
	}

	// JSON array inspection: item-level pagination + optional regex match per item JSON.
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var arr []any
		if err := json.Unmarshal(trimmed, &arr); err == nil {
			filtered := arr
			if grepRe != nil {
				filtered = make([]any, 0)
				for _, item := range arr {
					b, _ := json.Marshal(item)
					if grepRe.Match(b) {
						filtered = append(filtered, item)
					}
				}
			}
			total := len(filtered)
			if offset > total {
				offset = total
			}
			end := offset + limit
			if end > total {
				end = total
			}
			page := filtered[offset:end]
			return &InspectResult{
				Ref:        req.Ref,
				TotalItems: total,
				Returned:   len(page),
				Offset:     offset,
				Data:       page,
			}, nil
		}
	}

	// Plain text / JSON object inspection: line-level pagination + regex grep.
	lines := strings.Split(string(raw), "\n")
	if grepRe != nil {
		var matched []string
		for _, line := range lines {
			if grepRe.MatchString(line) {
				matched = append(matched, line)
			}
		}
		lines = matched
	}
	total := len(lines)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := lines[offset:end]
	return &InspectResult{
		Ref:        req.Ref,
		TotalItems: total,
		Returned:   len(page),
		Offset:     offset,
		Data:       strings.Join(page, "\n"),
	}, nil
}

// TransformRequest performs deterministic in-gateway filtering, field projection, sorting,
// and limiting on a JSON array stored in the Zero-Copy Data Plane — using zero LLM tokens.
type TransformRequest struct {
	Ref          string   `json:"ref"`
	Selector     string   `json:"selector,omitempty"`
	FilterField  string   `json:"filter_field,omitempty"`
	FilterOp     string   `json:"filter_op,omitempty"` // eq, ne, contains, gt, gte, lt, lte
	FilterValue  any      `json:"filter_value,omitempty"`
	SelectFields []string `json:"select_fields,omitempty"`
	SortBy       string   `json:"sort_by,omitempty"`
	Desc         bool     `json:"desc,omitempty"`
	Limit        int      `json:"limit,omitempty"`
}

// TransformResult holds the transformed JSON bytes and row count statistics.
type TransformResult struct {
	InputCount  int
	OutputCount int
	Data        []byte
}

// Transform runs deterministic filter/project/sort/limit operations directly on a stored JSON array.
func Transform(store *Store, req TransformRequest) (*TransformResult, error) {
	if strings.TrimSpace(req.Ref) == "" {
		return nil, fmt.Errorf("ref is required")
	}
	raw, err := ResolveHandleBytes(store, req.Ref)
	if err != nil {
		return nil, err
	}
	if req.Selector != "" {
		raw, err = ApplySelector(raw, req.Selector)
		if err != nil {
			return nil, err
		}
	}

	var rows []any
	if err := json.Unmarshal(bytes.TrimSpace(raw), &rows); err != nil {
		return nil, fmt.Errorf("cell__ref_transform requires a JSON array payload (use selector if nested): %w", err)
	}
	inputCount := len(rows)

	// 1. Filter
	if req.FilterField != "" {
		op := strings.ToLower(strings.TrimSpace(req.FilterOp))
		if op == "" {
			op = "eq"
		}
		filtered := make([]any, 0, len(rows))
		for _, item := range rows {
			obj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			val, exists := obj[req.FilterField]
			if !exists {
				continue
			}
			if matchCondition(val, op, req.FilterValue) {
				filtered = append(filtered, obj)
			}
		}
		rows = filtered
	}

	// 2. Sort
	if req.SortBy != "" {
		slices.SortStableFunc(rows, func(a, b any) int {
			ma, okA := a.(map[string]any)
			mb, okB := b.(map[string]any)
			if !okA || !okB {
				return 0
			}
			cmp := compareAny(ma[req.SortBy], mb[req.SortBy])
			if req.Desc {
				return -cmp
			}
			return cmp
		})
	}

	// 3. Limit
	if req.Limit > 0 && len(rows) > req.Limit {
		rows = rows[:req.Limit]
	}

	// 4. Field Projection
	if len(req.SelectFields) > 0 {
		projected := make([]any, 0, len(rows))
		for _, item := range rows {
			obj, ok := item.(map[string]any)
			if !ok {
				projected = append(projected, item)
				continue
			}
			sub := make(map[string]any, len(req.SelectFields))
			for _, f := range req.SelectFields {
				if v, exists := obj[f]; exists {
					sub[f] = v
				}
			}
			projected = append(projected, sub)
		}
		rows = projected
	}

	out, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	return &TransformResult{
		InputCount:  inputCount,
		OutputCount: len(rows),
		Data:        out,
	}, nil
}

func matchCondition(actual any, op string, expected any) bool {
	switch op {
	case "eq", "==":
		if na, okA := toFloat(actual); okA {
			if nb, okB := toFloat(expected); okB {
				return na == nb
			}
		}
		return fmt.Sprint(actual) == fmt.Sprint(expected)
	case "ne", "!=":
		return !matchCondition(actual, "eq", expected)
	case "contains":
		return strings.Contains(strings.ToLower(fmt.Sprint(actual)), strings.ToLower(fmt.Sprint(expected)))
	case "gt", ">":
		return compareAny(actual, expected) > 0
	case "gte", ">=":
		return compareAny(actual, expected) >= 0
	case "lt", "<":
		return compareAny(actual, expected) < 0
	case "lte", "<=":
		return compareAny(actual, expected) <= 0
	default:
		return false
	}
}

func compareAny(a, b any) int {
	if fa, okA := toFloat(a); okA {
		if fb, okB := toFloat(b); okB {
			switch {
			case fa < fb:
				return -1
			case fa > fb:
				return 1
			default:
				return 0
			}
		}
	}
	return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	default:
		return 0, false
	}
}
