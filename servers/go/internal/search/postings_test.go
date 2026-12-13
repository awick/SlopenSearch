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
	idx.DocValues = map[string]model.DocFieldValues{
		"z": model.DocFieldValuesFromMap(map[string][]any{"tag": {"blue", "red"}}),
		"a": model.DocFieldValuesFromMap(map[string][]any{"tag": {"yellow"}}),
		"b": model.DocFieldValuesFromMap(map[string][]any{"tag": {"red", "red"}}),
	}
	query := map[string]any{"terms": map[string]any{"tag": []any{"RED", "BLUE", "red"}}}
	got, ok := keywordCandidates(idx, query)
	want := []int32{0, 2}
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
	for _, last := range []int32{70, 1023} {
		postings := map[string][]int32{"first": {2, last}, "second": {2, 11, last}}
		want := []int32{2, 11, last}
		got := unionOrdinals(postings, []string{"second", "missing", "first", "second"}, len(order))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("last ordinal %d: got %v, want %v", last, got, want)
		}
	}
}

func TestPhraseCandidatesLeavePositionChecksToEvaluator(t *testing.T) {
	idx := model.NewIndex("items")
	idx.Mappings["properties"] = map[string]any{"title": map[string]any{"type": "text"}}
	idx.Order = []string{"ordered", "reversed", "other"}
	idx.DocValues = map[string]model.DocFieldValues{
		"ordered":  model.DocFieldValuesFromMap(map[string][]any{"title": {"Red blue"}}),
		"reversed": model.DocFieldValuesFromMap(map[string][]any{"title": {"blue red"}}),
		"other":    model.DocFieldValuesFromMap(map[string][]any{"title": {"red green"}}),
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
	idx.DocValues = map[string]model.DocFieldValues{
		"wide":        model.DocFieldValuesFromMap(map[string][]any{"tag": {"common"}}),
		"both":        model.DocFieldValuesFromMap(map[string][]any{"tag": {"common"}, "code": {"selected"}}),
		"only_filter": model.DocFieldValuesFromMap(map[string][]any{"code": {"selected"}}),
		"optional":    model.DocFieldValuesFromMap(map[string][]any{"tag": {"common"}, "code": {"extra"}}),
	}
	for _, id := range idx.Order {
		idx.Docs[id] = map[string]any{}
	}
	query := map[string]any{"bool": map[string]any{
		"must":   map[string]any{"match": map[string]any{"tag": "common"}},
		"filter": []any{map[string]any{"terms": map[string]any{"code": []any{"selected"}}}},
		"should": map[string]any{"term": map[string]any{"code": "extra"}},
	}}
	if got := boolCandidates(idx, query); !got.ok || !reflect.DeepEqual(got.ordinals, []int32{1}) {
		t.Fatalf("got %+v, want intersection [1]", got)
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
	if got := boolCandidates(idx, query); got.ok {
		t.Fatal("a match that can fail at evaluation time must retain the full scan")
	}
	query["bool"].(map[string]any)["must"] = map[string]any{"match": map[string]any{"tag": "common", "code": "extra"}}
	if got := boolCandidates(idx, query); got.ok {
		t.Fatal("a malformed match with several fields must retain the full scan")
	}
}

func TestTextMatchAndMultiMatchAndBoolCandidates(t *testing.T) {
	idx := model.NewIndex("docs")
	idx.Mappings["properties"] = map[string]any{
		"title":    map[string]any{"type": "text"},
		"body":     map[string]any{"type": "text"},
		"category": map[string]any{"type": "keyword"},
		"price":    map[string]any{"type": "float"},
	}
	idx.Order = []string{"d0", "d1", "d2", "d3"}
	idx.DocValues = map[string]model.DocFieldValues{
		"d0": model.DocFieldValuesFromMap(map[string][]any{"title": {"alpha"}, "body": {"quick brown fox"}, "category": {"books"}, "price": {10.0}}),
		"d1": model.DocFieldValuesFromMap(map[string][]any{"title": {"beta"}, "body": {"quick dog"}, "category": {"books"}, "price": {50.0}}),
		"d2": model.DocFieldValuesFromMap(map[string][]any{"title": {"gamma"}, "body": {"brown bear"}, "category": {"games"}, "price": {20.0}}),
		"d3": model.DocFieldValuesFromMap(map[string][]any{"title": {"fox"}, "body": {"lazy cat"}, "category": {"books"}, "price": {5.0}}),
	}
	for _, id := range idx.Order {
		idx.Docs[id] = map[string]any{}
	}

	// Single-term match
	got, ok := textMatchCandidates(idx, map[string]any{"match": map[string]any{"body": "quick"}})
	if !ok || !reflect.DeepEqual(got, []int32{0, 1}) {
		t.Fatalf("match single term: got %v, %t", got, ok)
	}
	// AND match intersects postings
	got, ok = textMatchCandidates(idx, map[string]any{"match": map[string]any{"body": map[string]any{"query": "quick brown", "operator": "and"}}})
	if !ok || !reflect.DeepEqual(got, []int32{0}) {
		t.Fatalf("match AND: got %v, %t", got, ok)
	}
	// OR match unions postings
	got, ok = textMatchCandidates(idx, map[string]any{"match": map[string]any{"body": "quick lazy"}})
	if !ok || !reflect.DeepEqual(got, []int32{0, 1, 3}) {
		t.Fatalf("match OR: got %v, %t", got, ok)
	}
	// multi_match unions across fields
	got, ok = multiMatchCandidates(idx, map[string]any{"multi_match": map[string]any{"query": "fox", "fields": []any{"title^2", "body"}}})
	if !ok || !reflect.DeepEqual(got, []int32{0, 3}) {
		t.Fatalf("multi_match: got %v, %t", got, ok)
	}
	// bool with match + keyword filter + range filter intersects fast clauses
	bq := map[string]any{"bool": map[string]any{
		"must":   []any{map[string]any{"match": map[string]any{"body": "brown"}}},
		"filter": []any{map[string]any{"term": map[string]any{"category": "books"}}, map[string]any{"range": map[string]any{"price": map[string]any{"gte": 5, "lte": 100}}}},
	}}
	res := boolCandidates(idx, bq)
	if !res.ok || !reflect.DeepEqual(res.ordinals, []int32{0}) {
		t.Fatalf("bool match+term+range: got %+v", res)
	}
}
