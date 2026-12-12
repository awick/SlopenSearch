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
