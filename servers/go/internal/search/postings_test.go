package search

import (
	"reflect"
	"testing"

	"slopensearch/internal/model"
)

func TestKeywordCandidatesKeepOrderAndNormalize(t *testing.T) {
	idx := model.NewIndex("items")
	idx.Mappings["properties"] = map[string]any{"tag": map[string]any{"type": "keyword", "normalizer": "lowercase"}}
	idx.Order = []string{"z", "a", "b"}
	for _, id := range idx.Order {
		idx.Docs[id] = map[string]any{}
	}
	idx.DocValues = map[string]map[string][]any{
		"z": {"tag": {"blue", "red"}},
		"a": {"tag": {"yellow"}},
		"b": {"tag": {"red", "red"}},
	}
	query := map[string]any{"terms": map[string]any{"tag": []any{"RED", "BLUE", "red"}}}
	got, ok := keywordCandidates(idx, query)
	want := []model.Posting{{ID: "z", Ordinal: 0}, {ID: "b", Ordinal: 2}}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %t, want %v", got, ok, want)
	}
	idx.Settings["max_terms_count"] = 2
	if _, ok := keywordCandidates(idx, query); ok {
		t.Fatal("a query over the term limit must use the evaluator")
	}
}

func TestPhraseCandidatesLeavePositionChecksToEvaluator(t *testing.T) {
	idx := model.NewIndex("items")
	idx.Mappings["properties"] = map[string]any{"title": map[string]any{"type": "text"}}
	idx.Order = []string{"ordered", "reversed", "other"}
	idx.DocValues = map[string]map[string][]any{
		"ordered":  {"title": {"Red blue"}},
		"reversed": {"title": {"blue red"}},
		"other":    {"title": {"red green"}},
	}
	for _, id := range idx.Order {
		idx.Docs[id] = map[string]any{}
	}
	query := map[string]any{"match_phrase": map[string]any{"title": "red blue"}}
	var visited, matched []string
	for _, id := range CandidateDocs(idx, query) {
		visited = append(visited, id)
		ok, _, err := NewQueryCtxForDoc(idx, id, idx.Docs[id]).Eval(query)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			matched = append(matched, id)
		}
	}
	if !reflect.DeepEqual(visited, []string{"ordered", "reversed"}) || !reflect.DeepEqual(matched, []string{"ordered"}) {
		t.Fatalf("visited %v, matched %v", visited, matched)
	}
}
