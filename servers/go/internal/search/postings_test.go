package search

import (
	"reflect"
	"strconv"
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

func TestPostingUnionDenseAndSparse(t *testing.T) {
	order := make([]string, 1_024)
	for i := range order {
		order[i] = strconv.Itoa(i)
	}
	for _, last := range []int{70, 1023} {
		first := model.Posting{ID: order[2], Ordinal: 2}
		middle := model.Posting{ID: order[11], Ordinal: 11}
		end := model.Posting{ID: order[last], Ordinal: last}
		postings := map[string][]model.Posting{"first": {first, end}, "second": {first, middle, end}}
		want := []model.Posting{first, middle, end}
		got := unionPostings(postings, []string{"second", "missing", "first", "second"}, order)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("last ordinal %d: got %v, want %v", last, got, want)
		}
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

func TestBoolCandidatesUseSmallestRequiredClause(t *testing.T) {
	idx := model.NewIndex("items")
	idx.Mappings["properties"] = map[string]any{
		"tag": map[string]any{"type": "keyword"}, "code": map[string]any{"type": "keyword"},
	}
	idx.Order = []string{"wide", "both", "only_filter", "optional"}
	idx.DocValues = map[string]map[string][]any{
		"wide":        {"tag": {"common"}},
		"both":        {"tag": {"common"}, "code": {"selected"}},
		"only_filter": {"code": {"selected"}},
		"optional":    {"tag": {"common"}, "code": {"extra"}},
	}
	for _, id := range idx.Order {
		idx.Docs[id] = map[string]any{}
	}
	query := map[string]any{"bool": map[string]any{
		"must":   map[string]any{"match": map[string]any{"tag": "common"}},
		"filter": []any{map[string]any{"terms": map[string]any{"code": []any{"selected"}}}},
		"should": map[string]any{"term": map[string]any{"code": "extra"}},
	}}
	if got, ok := boolCandidates(idx, query); !ok || !reflect.DeepEqual(got, []model.Posting{{ID: "both", Ordinal: 1}, {ID: "only_filter", Ordinal: 2}}) {
		t.Fatalf("got %v, %t, want candidates from the required filter", got, ok)
	}
	var matched []string
	for _, id := range CandidateDocs(idx, query) {
		ok, _, err := NewQueryCtxForDoc(idx, id, idx.Docs[id]).Eval(query)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			matched = append(matched, id)
		}
	}
	if !reflect.DeepEqual(matched, []string{"both"}) {
		t.Fatalf("matched %v, want [both]", matched)
	}
	query["bool"].(map[string]any)["must"] = map[string]any{"match": map[string]any{"tag": map[string]any{"query": "common", "operator": "invalid"}}}
	if _, ok := boolCandidates(idx, query); ok {
		t.Fatal("a match that can fail at evaluation time must retain the full scan")
	}
	query["bool"].(map[string]any)["must"] = map[string]any{"match": map[string]any{"tag": "common", "code": "extra"}}
	if _, ok := boolCandidates(idx, query); ok {
		t.Fatal("a malformed match with several fields must retain the full scan")
	}
}
