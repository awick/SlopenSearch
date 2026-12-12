package search

import (
	"encoding/json"
	"iter"
	"slices"
	"strings"

	"slopensearch/internal/analysis"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

// CandidateDocs iterates the search view in document order. Supported queries
// use postings to narrow candidates before ordinary filtering and scoring.
func CandidateDocs(idx *model.Index, query map[string]any) iter.Seq2[int, string] {
	postings, ok := keywordCandidates(idx, query)
	if !ok {
		postings, ok = phraseCandidates(idx, query)
	}
	if !ok {
		return slices.All(idx.Order)
	}
	return func(yield func(int, string) bool) {
		for _, posting := range postings {
			if !yield(posting.Ordinal, posting.ID) {
				return
			}
		}
	}
}

func keywordCandidates(idx *model.Index, query map[string]any) ([]model.Posting, bool) {
	if len(query) != 1 {
		return nil, false
	}
	field, terms, ok := inlineKeywordTerms(idx, query)
	if !ok || field == "" || strings.HasPrefix(field, "_") || strings.Contains(field, "#") {
		return nil, false
	}
	def, _ := mapping.FieldDef(idx, field)
	if def["type"] != "keyword" || (def["index"] == false && def["doc_values"] == false) {
		return nil, false
	}
	if _, nested := nestedAncestorPath(idx, field); nested {
		return nil, false
	}
	postings := idx.FieldPostings(field, "keyword", func(values []any, add func(string)) bool {
		for _, value := range values {
			s, ok := value.(string)
			if !ok {
				return false
			}
			add(s)
		}
		return true
	})
	if postings == nil {
		return nil, false
	}
	for i, term := range terms {
		terms[i] = mapping.NormalizeQueryValue(idx, field, term)
	}
	return unionPostings(postings, terms), true
}

func unionPostings(postings map[string][]model.Posting, terms []string) []model.Posting {
	if len(terms) == 1 {
		return postings[terms[0]]
	}
	seen := make(map[int]bool)
	seenTerms := make(map[string]bool, len(terms))
	var candidates []model.Posting
	for _, term := range terms {
		if seenTerms[term] {
			continue
		}
		seenTerms[term] = true
		for _, posting := range postings[term] {
			if !seen[posting.Ordinal] {
				seen[posting.Ordinal] = true
				candidates = append(candidates, posting)
			}
		}
	}
	slices.SortFunc(candidates, func(a, b model.Posting) int { return a.Ordinal - b.Ordinal })
	return candidates
}

func phraseCandidates(idx *model.Index, query map[string]any) ([]model.Posting, bool) {
	body, _ := query["match_phrase"].(map[string]any)
	if len(query) != 1 || len(body) != 1 {
		return nil, false
	}
	for field, raw := range body {
		def, _ := mapping.FieldDef(idx, field)
		if opts := def["index_options"]; opts == "docs" || opts == "freqs" {
			return nil, false
		}
		ft, _ := def["type"].(string)
		if ft != "text" && ft != "match_only_text" && ft != "search_as_you_type" {
			return nil, false
		}
		text, opts := QueryText(raw)
		if options, ok := opts.(map[string]any); ok {
			if slop, ok := jsonv.ToFloat(options["slop"]); ok && slop < 0 {
				return nil, false
			}
		}
		c := QueryCtx{Idx: idx}
		phrase := c.preparePhrase(c.quoteAnalyzerName(field, opts), text)
		if phrase.hasSynonyms || len(phrase.tokens) == 0 {
			return nil, false
		}
		postings := textPostings(idx, field)
		if postings == nil {
			return nil, false
		}
		// A matching phrase must contain even its rarest required token.
		candidates := postings[phrase.tokens[0].Term]
		for _, token := range phrase.tokens[1:] {
			if found := postings[token.Term]; len(found) < len(candidates) {
				candidates = found
			}
		}
		return candidates, true
	}
	return nil, false
}

// TextTermCandidates returns documents with any of the already analyzed terms.
func TextTermCandidates(idx *model.Index, field string, terms []string) ([]model.Posting, bool) {
	postings := textPostings(idx, field)
	if postings == nil {
		return nil, false
	}
	return unionPostings(postings, terms), true
}

func textPostings(idx *model.Index, field string) map[string][]model.Posting {
	def, _ := mapping.FieldDef(idx, field)
	ft, _ := def["type"].(string)
	if (ft != "text" && ft != "match_only_text" && ft != "search_as_you_type") || def["index"] == false || strings.HasPrefix(field, "_") {
		return nil
	}
	if _, nested := nestedAncestorPath(idx, field); nested {
		return nil
	}
	// Analyzer settings can change independently of mappings and doc values.
	settings, err := json.Marshal(idx.Settings)
	if err != nil {
		return nil
	}
	c := QueryCtx{Idx: idx}
	analyzer := c.indexAnalyzerName(field)
	analysisIndex := mapping.AnalysisIndex(idx)
	return idx.FieldPostings(field, "text\x00"+analyzer+"\x00"+string(settings), func(values []any, add func(string)) bool {
		for _, value := range values {
			s, _ := jsonv.ScalarString(value)
			for _, token := range analysis.Tokens(analysisIndex, analyzer, s) {
				add(token.Term)
			}
		}
		return true
	})
}

func inlineKeywordTerms(idx *model.Index, query map[string]any) (string, []string, bool) {
	if body, ok := query["term"].(map[string]any); ok && len(body) == 1 {
		for field, raw := range body {
			if spec, wrapped := raw.(map[string]any); wrapped {
				for name := range spec {
					if name != "value" && name != "boost" && name != "_name" {
						return "", nil, false
					}
				}
				raw = spec["value"]
			}
			if value, ok := raw.(string); ok {
				return field, []string{value}, true
			}
		}
	}
	body, _ := query["terms"].(map[string]any)
	var field string
	var values []any
	for name, raw := range body {
		if name == "boost" || name == "_name" {
			continue
		}
		if field != "" {
			return "", nil, false
		}
		var ok bool
		values, ok = raw.([]any)
		if !ok || name == "" {
			return "", nil, false
		}
		field = name
	}
	if field == "" || len(values) == 0 || len(values) > maxTermsCount(idx) {
		return "", nil, false
	}
	terms := make([]string, len(values))
	for i, value := range values {
		var ok bool
		terms[i], ok = value.(string)
		if !ok {
			return "", nil, false
		}
	}
	return field, terms, true
}
