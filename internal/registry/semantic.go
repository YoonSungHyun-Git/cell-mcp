package registry

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// ScoredTool pairs a registry ToolEntry with its computed relevance score.
type ScoredTool struct {
	Entry        ToolEntry `json:"entry"`
	Score        float64   `json:"score"`
	MatchedTerms []string  `json:"matched_terms,omitempty"`
}

// Embedder is an optional extension hook for plugging in external vector embedding models
// (e.g., local Ollama, ONNX, or remote embedding APIs). When nil, SemanticRouter runs
// 100% locally using hybrid BM25 + character n-gram cosine similarity.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
}

// SemanticRouter performs lightweight, zero-dependency intent matching across large MCP
// tool catalogs using field-weighted BM25, Unicode/camelCase tokenization, and character
// n-gram cosine similarity (plus optional vector embeddings when an Embedder is attached).
type SemanticRouter struct {
	mode     config.RoutingMode
	embedder Embedder
}

// NewSemanticRouter creates a SemanticRouter for the given routing mode.
func NewSemanticRouter(mode config.RoutingMode, embedder Embedder) *SemanticRouter {
	if mode == "" {
		mode = config.RoutingModeSemantic
	}
	return &SemanticRouter{
		mode:     mode,
		embedder: embedder,
	}
}

func (s *SemanticRouter) Mode() config.RoutingMode { return s.mode }

// SelectTools returns the top-limit ToolEntries ranked for query.
func (s *SemanticRouter) SelectTools(query string, all []ToolEntry, limit int) []ToolEntry {
	ranked := s.RankTools(context.Background(), query, all, limit)
	out := make([]ToolEntry, len(ranked))
	for i, r := range ranked {
		out[i] = r.Entry
	}
	return out
}

// RankTools scores and ranks candidate tools against a natural-language or keyword intent query.
func (s *SemanticRouter) RankTools(ctx context.Context, query string, all []ToolEntry, limit int) []ScoredTool {
	if len(all) == 0 {
		return nil
	}

	q := strings.TrimSpace(query)
	if q == "" {
		sorted := slices.Clone(all)
		slices.SortFunc(sorted, func(a, b ToolEntry) int {
			return strings.Compare(a.QualifiedName, b.QualifiedName)
		})
		if limit > 0 && len(sorted) > limit {
			sorted = sorted[:limit]
		}
		out := make([]ScoredTool, len(sorted))
		for i, e := range sorted {
			out[i] = ScoredTool{Entry: e, Score: 1.0}
		}
		return out
	}

	qLower := strings.ToLower(q)
	qTokens := tokenize(q)
	qNgrams := charNgrams(qLower, 3)

	// Optional dense embedding for query.
	var qVec []float32
	if s.embedder != nil {
		if vec, err := s.embedder.Embed(ctx, q); err == nil && len(vec) > 0 {
			qVec = vec
		}
	}

	// Prepare tokenized weighted documents for BM25 corpus statistics.
	type docInfo struct {
		entry       ToolEntry
		tf          map[string]float64
		docLen      float64
		fullText    string
		nameLower   string
		origLower   string
		schemaTerms string
	}

	docs := make([]docInfo, len(all))
	df := make(map[string]int)
	var totalDocLen float64

	for i, e := range all {
		schemaText := extractSchemaText(e.Tool.InputSchema)
		desc := ""
		if e.Tool != nil {
			desc = e.Tool.Description
		}
		tagsText := strings.Join(e.Tags, " ")

		tf := make(map[string]float64)
		addWeightedTokens(tf, tokenize(e.OriginalName), 3.0)
		addWeightedTokens(tf, tokenize(e.ServerName+" "+tagsText), 2.0)
		addWeightedTokens(tf, tokenize(desc), 1.5)
		addWeightedTokens(tf, tokenize(schemaText), 1.0)

		var docLen float64
		for term, w := range tf {
			docLen += w
			df[term]++
		}
		totalDocLen += docLen

		fullText := strings.ToLower(strings.Join([]string{
			e.QualifiedName,
			e.ServerName,
			e.OriginalName,
			tagsText,
			desc,
			schemaText,
		}, " "))

		docs[i] = docInfo{
			entry:       e,
			tf:          tf,
			docLen:      docLen,
			fullText:    fullText,
			nameLower:   strings.ToLower(e.QualifiedName),
			origLower:   strings.ToLower(e.OriginalName),
			schemaTerms: strings.ToLower(schemaText),
		}
	}

	numDocs := float64(len(docs))
	avgDocLen := totalDocLen / numDocs
	if avgDocLen <= 0 {
		avgDocLen = 1.0
	}

	const (
		bm25K1 = 1.5
		bm25B  = 0.75
	)

	scored := make([]ScoredTool, 0, len(docs))
	for _, d := range docs {
		var bm25 float64
		var matched []string
		seenMatch := make(map[string]struct{})

		for _, qt := range qTokens {
			if freq, ok := d.tf[qt]; ok {
				idf := math.Log(1.0 + (numDocs-float64(df[qt])+0.5)/(float64(df[qt])+0.5))
				denom := freq + bm25K1*(1.0-bm25B+bm25B*(d.docLen/avgDocLen))
				bm25 += idf * (freq * (bm25K1 + 1.0)) / denom
				if _, dup := seenMatch[qt]; !dup {
					seenMatch[qt] = struct{}{}
					matched = append(matched, qt)
				}
			} else if len(qt) >= 3 && strings.Contains(d.fullText, qt) {
				// Partial substring match (useful for Korean agglutinative words & compound identifiers).
				bm25 += 0.65
				if _, dup := seenMatch[qt]; !dup {
					seenMatch[qt] = struct{}{}
					matched = append(matched, qt)
				}
			}
		}

		// Direct identifier match boosts.
		var boost float64
		switch {
		case d.nameLower == qLower || d.origLower == qLower:
			boost += 5.0
		case strings.Contains(d.nameLower, qLower):
			boost += 2.5
		case strings.Contains(d.fullText, qLower):
			boost += 1.2
		}

		// Character 3-gram cosine similarity catches fuzzy/multilingual matches.
		ngramSim := cosineMap(qNgrams, charNgrams(d.fullText, 3))
		score := bm25 + boost + ngramSim*2.0

		// Optional dense vector embedding similarity.
		if len(qVec) > 0 && s.embedder != nil {
			if dVec, err := s.embedder.Embed(ctx, d.fullText); err == nil && len(dVec) == len(qVec) {
				if sim := cosineVec(qVec, dVec); sim > 0 {
					score += sim * 4.0
				}
			}
		}

		// Filter out completely unrelated tools (noise floor).
		if score < 0.15 {
			continue
		}

		scored = append(scored, ScoredTool{
			Entry:        d.entry,
			Score:        math.Round(score*1000) / 1000,
			MatchedTerms: matched,
		})
	}

	slices.SortFunc(scored, func(a, b ScoredTool) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		return strings.Compare(a.Entry.QualifiedName, b.Entry.QualifiedName)
	})

	if limit > 0 && len(scored) > limit {
		scored = scored[:limit]
	}
	return scored
}

func addWeightedTokens(tf map[string]float64, tokens []string, weight float64) {
	for _, tok := range tokens {
		tf[tok] += weight
	}
}

// tokenize splits text into lowercase Unicode terms, separating punctuation, underscores,
// hyphens, and camelCase/PascalCase transitions (e.g. "createPullRequest" -> "create", "pull", "request").
func tokenize(text string) []string {
	if text == "" {
		return nil
	}
	runes := []rune(text)
	var tokens []string
	var cur []rune

	flush := func() {
		if len(cur) == 0 {
			return
		}
		tok := strings.ToLower(string(cur))
		if tok != "" {
			tokens = append(tokens, tok)
		}
		cur = cur[:0]
	}

	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 {
			prev := cur[len(cur)-1]
			// Split lower->upper camelCase boundary (e.g. get|Weather)
			if unicode.IsLower(prev) && unicode.IsUpper(r) {
				flush()
			} else if unicode.IsUpper(prev) && unicode.IsUpper(r) && i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
				// Split acronym boundary (e.g. HTTP|Server)
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return tokens
}

// charNgrams extracts character n-gram term frequencies (Unicode rune-safe).
func charNgrams(text string, n int) map[string]float64 {
	cleaned := strings.Join(strings.Fields(text), " ")
	runes := []rune(cleaned)
	if len(runes) == 0 {
		return nil
	}
	out := make(map[string]float64)
	if len(runes) < n {
		out[string(runes)] = 1
		return out
	}
	for i := 0; i <= len(runes)-n; i++ {
		gram := string(runes[i : i+n])
		if strings.TrimSpace(gram) == "" {
			continue
		}
		out[gram]++
	}
	return out
}

func cosineMap(a, b map[string]float64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	var dot, normA, normB float64
	for k, va := range a {
		normA += va * va
		if vb, ok := b[k]; ok {
			dot += va * vb
		}
	}
	if dot == 0 {
		return 0
	}
	for _, vb := range b {
		normB += vb * vb
	}
	denom := math.Sqrt(normA) * math.Sqrt(normB)
	if denom == 0 {
		return 0
	}
	return dot / denom
}

func cosineVec(a, b []float32) float64 {
	var dot, normA, normB float64
	for i := range a {
		fa, fb := float64(a[i]), float64(b[i])
		dot += fa * fb
		normA += fa * fa
		normB += fb * fb
	}
	denom := math.Sqrt(normA) * math.Sqrt(normB)
	if denom == 0 {
		return 0
	}
	return dot / denom
}

// extractSchemaText pulls property names and descriptions out of a JSON Schema so
// intent queries referencing parameter concepts (e.g. "branch", "latitude", "sql") also match.
func extractSchemaText(schema any) string {
	if schema == nil {
		return ""
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return ""
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return ""
	}
	props, ok := root["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return ""
	}
	var parts []string
	for propName, propVal := range props {
		parts = append(parts, propName)
		if pm, ok := propVal.(map[string]any); ok {
			if desc, ok := pm["description"].(string); ok && desc != "" {
				parts = append(parts, desc)
			}
		}
	}
	return strings.Join(parts, " ")
}
