package search

import (
	"testing"

	"slopensearch/internal/model"
)

func TestQueryPlanKeywordTerms(t *testing.T) {
	idx := &model.Index{
		Mappings: map[string]any{"properties": map[string]any{
			"tag": map[string]any{"type": "keyword", "normalizer": "lowercase"},
		}},
		DocValues: map[string]model.DocFieldValues{
			"first":  model.DocFieldValuesFromMap(map[string][]any{"tag": {"red", "green"}}),
			"second": model.DocFieldValuesFromMap(map[string][]any{"tag": {"blue"}}),
		},
	}
	queryWithTerm := func(value any) map[string]any {
		terms := make([]any, 64)
		for i := range terms {
			terms[i] = "unmatched"
		}
		terms[0] = value
		return map[string]any{"terms": map[string]any{"tag": terms, "boost": 2}}
	}
	red, blue := queryWithTerm("RED"), queryWithTerm("BLUE")
	invalid := queryWithTerm("RED")
	invalid["terms"].(map[string]any)["tag"].([]any)[63] = map[string]any{"x": "bad"}
	var plan QueryPlan
	for _, tc := range []struct {
		query map[string]any
		id    string
	}{
		{red, "first"}, {red, "second"}, {blue, "first"}, {blue, "second"},
		{invalid, "first"}, {invalid, "second"},
	} {
		want, wantScore, wantErr := NewQueryCtxForDoc(idx, tc.id, nil).Eval(tc.query)
		got, gotScore, gotErr := plan.ForDoc(idx, tc.id, nil).Eval(tc.query)
		if got != want || gotScore != wantScore || (gotErr == nil) != (wantErr == nil) ||
			(gotErr != nil && (gotErr.Type != wantErr.Type || gotErr.Reason != wantErr.Reason)) {
			t.Fatalf("doc %s: got (%v, %v, %v), want (%v, %v, %v)", tc.id, got, gotScore, gotErr, want, wantScore, wantErr)
		}
	}
	if len(plan.keywordTerms) != 3 {
		t.Errorf("got %d cached lists, want 3", len(plan.keywordTerms))
	}
}

func TestQueryPlanScriptParams(t *testing.T) {
	idx := &model.Index{DocValues: map[string]model.DocFieldValues{"1": model.NewDocFieldValues(0)}}
	queryWithFactor := func(factor int) map[string]any {
		return map[string]any{"script_score": map[string]any{
			"query":  map[string]any{"match_all": map[string]any{}},
			"script": map[string]any{"source": "params.factor", "params": map[string]any{"factor": factor}},
		}}
	}
	var plan QueryPlan
	doc := plan.ForDoc(idx, "1", nil)
	first, second := queryWithFactor(2), queryWithFactor(3)
	for _, tc := range []struct {
		query map[string]any
		want  float64
	}{{first, 2}, {second, 3}, {first, 2}} {
		matched, score, err := doc.Eval(tc.query)
		if !matched || score != tc.want || err != nil {
			t.Fatalf("got (%v, %v, %v), want score %v", matched, score, err, tc.want)
		}
	}
	if len(plan.scripts) != 2 {
		t.Errorf("got %d cached scripts, want 2", len(plan.scripts))
	}
}
