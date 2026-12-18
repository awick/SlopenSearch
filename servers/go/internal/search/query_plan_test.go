package search

import (
	"strconv"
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

func TestDirectScriptScoreLog1p(t *testing.T) {
	idx := model.NewIndex("scores")
	idx.Mappings["properties"] = map[string]any{"n": map[string]any{"type": "double"}}
	idx.DocValues = make(map[string]model.DocFieldValues, 64)
	for i := range 64 {
		id := strconv.Itoa(i)
		idx.Order = append(idx.Order, id)
		idx.DocValues[id] = model.DocFieldValuesFromMap(map[string][]any{"n": {float64(i) * 1e-20}})
	}
	script := map[string]any{"source": "Math.log1p(doc['n'].value)"}
	query := map[string]any{"script_score": map[string]any{
		"query":  map[string]any{"match_all": map[string]any{}},
		"script": script,
	}}
	direct, ok := PrepareDirectScore(idx, query)
	if !ok {
		t.Fatal("log1p did not compile for columnar scoring")
	}
	hits, total, ok := direct.EvalTopScores(idx, 10, true, false, false, 0)
	if !ok || total != len(idx.Order) || len(hits) != 10 {
		t.Fatalf("columnar scoring returned %d hits out of %d matches, ok=%v", len(hits), total, ok)
	}
	var plan QueryPlan
	for i, hit := range hits {
		wantID := idx.Order[len(idx.Order)-1-i]
		matched, score, err := plan.ForDoc(idx, wantID, nil).Eval(query)
		if err != nil || !matched || hit.Id != wantID || hit.Score != score {
			t.Fatalf("hit %d: got %s at score %g, want %s at score %g (matched=%v, error=%v)", i, hit.Id, hit.Score, wantID, score, matched, err)
		}
	}
	script["source"] = "Math.log1p(doc['n'].value / 2)"
	if _, ok := PrepareDirectScore(idx, query); ok {
		t.Fatal("log1p with arithmetic should use the regular scorer")
	}
}
