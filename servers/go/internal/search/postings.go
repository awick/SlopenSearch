package search

import (
	"iter"
	"slices"
	"strings"

	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

// CandidateDocs iterates the search view in document order. Exact keyword
// queries can use a smaller set of candidates and use the ordinary evaluator
// for filtering and scoring them.
func CandidateDocs(idx *model.Index, query map[string]any) iter.Seq2[int, string] {
	postings, ok := keywordCandidates(idx, query)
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
	if len(query) != 1 || idx.HasStale() {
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
	postings := idx.FieldPostings(field, func(values []any, add func(string)) bool {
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
	if len(terms) == 1 {
		return postings[mapping.NormalizeQueryValue(idx, field, terms[0])], true
	}
	seen := make(map[int]bool)
	seenTerms := make(map[string]bool, len(terms))
	var candidates []model.Posting
	for _, value := range terms {
		term := mapping.NormalizeQueryValue(idx, field, value)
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
	return candidates, true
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
