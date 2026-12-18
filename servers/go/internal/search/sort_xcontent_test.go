package search

import (
	"reflect"
	"slices"
	"strconv"
	"testing"

	"slopensearch/internal/model"
)

func TestBoundedSortMatchesStablePrefix(t *testing.T) {
	hits := make([]MultiHit, 96)
	for i := range hits {
		hits[i] = MultiHit{Id: string(rune('a' + i)), Score: float64(i % 3), DocOrdinal: i%4 + 1}
	}
	specs := []SortSpec{{Field: "_score", Desc: true}, {Field: "_doc"}}
	full, err := SortHits(slices.Clone(hits), specs, nil, -1)
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{0, 1, 7, 17, 24, 25, 95} {
		got, err := SortHits(slices.Clone(hits), specs, nil, limit)
		if err != nil || !slices.EqualFunc(got, full[:limit], func(a, b MultiHit) bool { return a.Id == b.Id }) {
			t.Fatalf("limit %d: sort returned a different prefix or error %v", limit, err)
		}
	}
}

func TestTopScoresMatchStablePrefixAndCountAllHits(t *testing.T) {
	hits := make([]MultiHit, 64)
	for i := range hits {
		hits[i] = MultiHit{Id: strconv.Itoa(i), Score: float64((i * 127) % 13)}
	}
	want := slices.Clone(hits)
	slices.SortStableFunc(want, func(a, b MultiHit) int {
		return int(b.Score - a.Score)
	})
	for _, limit := range []int{1, 6, 19, 80} {
		top := NewTopScores(limit)
		for _, hit := range hits {
			top.Add(hit)
		}
		got, total := top.Results()
		if total != len(hits) || !slices.EqualFunc(got, want[:min(limit, len(hits))], func(a, b MultiHit) bool { return a.Id == b.Id }) {
			t.Fatalf("limit %d: wrong total or unstable score order", limit)
		}
	}
}

func TestNumericSortColumnsMatchGeneralValues(t *testing.T) {
	idx := model.NewIndex("numbers")
	idx.Mappings["properties"] = map[string]any{
		"value": map[string]any{"type": "double"}, "stamp": map[string]any{"type": "date"},
	}
	idx.DocValues = make(map[string]model.DocFieldValues)
	hits := make([]MultiHit, 600)
	for i := range hits {
		id := strconv.Itoa(i)
		idx.Order = append(idx.Order, id)
		vals := map[string][]any{"stamp": {int64(i % 7)}, "value": {float64(i%3) + 0.25}}
		switch i % 5 {
		case 0:
			delete(vals, "stamp")
		case 1:
			vals["value"] = append(vals["value"], 6.5)
		}
		idx.DocValues[id] = model.DocFieldValuesFromMap(vals)
		hits[i] = MultiHit{Idx: idx, Id: id, DocOrdinal: i + 1}
	}
	specs := []SortSpec{{Field: "stamp", Desc: true}, {Field: "value"}}
	prepared := slices.Clone(specs)
	after := []any{"1970-01-01T00:00:00.003Z", 1.25}
	PrepareNumericSortColumns(idx, prepared, after, len(hits))
	for _, sp := range prepared {
		if sp.numeric == nil {
			t.Fatalf("column for %s wasn't prepared", sp.Field)
		}
	}
	for _, hit := range hits {
		if IsAfter(hit, specs, after) != IsAfter(hit, prepared, after) {
			t.Fatalf("search_after differs for document %s", hit.Id)
		}
		for i, sp := range specs {
			if a, b := SortOutputValue(hit, sp), SortOutputValue(hit, prepared[i]); !reflect.DeepEqual(a, b) {
				t.Fatalf("%s for %s: got %v, want %v", sp.Field, hit.Id, b, a)
			}
		}
	}
	got, err := SortHits(slices.Clone(hits), prepared, []*model.Index{idx}, 30)
	if err != nil {
		t.Fatal(err)
	}
	want, err := SortHits(slices.Clone(hits), specs, []*model.Index{idx}, 30)
	if err != nil || !slices.EqualFunc(got, want, func(a, b MultiHit) bool { return a.Id == b.Id }) {
		t.Fatalf("bounded sort with columns returned a different page or error %v", err)
	}
}

func TestOrdinalSortAfterUsesKeywordTieBreaker(t *testing.T) {
	idx := model.NewIndex("items")
	idx.Mappings["properties"] = map[string]any{
		"n": map[string]any{"type": "long"}, "tag": map[string]any{"type": "keyword"},
	}
	idx.DocValues = make(map[string]model.DocFieldValues, 600)
	for i := range 600 {
		id := strconv.Itoa(i)
		idx.Order = append(idx.Order, id)
		idx.DocValues[id] = model.DocFieldValuesFromMap(map[string][]any{"n": {int64(i % 3)}, "tag": {id}})
	}
	for _, descending := range []bool{false, true} {
		specs := []SortSpec{{Field: "n", Desc: descending}, {Field: "tag"}}
		after := []any{int64(1), "50"}
		PrepareNumericSortColumns(idx, specs, after, len(idx.Order))
		if specs[0].numeric == nil {
			t.Fatal("numeric column wasn't prepared")
		}
		want := NewTopSortCollector(10, specs, after)
		got := NewTopSortCollector(10, specs, after)
		for i, id := range idx.Order {
			want.Add(MultiHit{Idx: idx, Id: id, DocOrdinal: i + 1})
			got.AddOrdinal(idx, int32(i))
		}
		wantHits, _ := want.Results()
		gotHits, total := got.Results()
		if total != len(idx.Order) || !slices.EqualFunc(gotHits, wantHits, func(a, b MultiHit) bool { return a.Id == b.Id }) {
			t.Fatalf("descending=%v: ordinal collection returned a different page (matched %d documents)", descending, total)
		}
	}
}

// Expected reasons from OpenSearch 3.9 (test_field_sort_parse_error and probes).
func TestCheckSortClauses(t *testing.T) {
	tests := []struct{ body, reason, cause string }{
		{`{"sort":[{"n":{"mode":"bogus"}}]}`, "[1:23] [field_sort] failed to parse field [mode]", "Unknown SortMode [bogus]"},
		{`{"sort":["k",{"n":{"order":"up"}}]}`, "[1:28] [field_sort] failed to parse field [order]",
			"No enum constant org.opensearch.search.sort.SortOrder.UP"},
		{"{\n  \"sort\": [\n    {\"n\": {\"mode\": \"bogus\"}}\n  ]\n}", "[3:20] [field_sort] failed to parse field [mode]",
			"Unknown SortMode [bogus]"},
		{`{"sort":[{"n":{"numeric_type":"x"}}]}`, "[1:31] [field_sort] failed to parse field [numeric_type]",
			"invalid value for [numeric_type], must be [long, double, date, date_nanos], got x"},
		{`{"sort":[{"n":{"foo":1}}]}`, "[1:16] [field_sort] unknown field [foo]", ""},
		{`{"sort":[{"n":{"format":"x"}}]}`, "[1:16] [field_sort] unknown field [format]", ""},
		{`{"sort":[{"n":{"missing":{}}}]}`, "[1:26] [field_sort] missing doesn't support values of type: START_OBJECT", ""},
		{`{"sort":[{"n":{"order":1}}]}`, "[1:24] [field_sort] order doesn't support values of type: VALUE_NUMBER", ""},
		{`{"sort":[{"n":{"order":null}}]}`, "[1:24] [field_sort] order doesn't support values of type: VALUE_NULL", ""},
		{`{"sort":[{"n":{"foo":1,"mode":"bogus"}}]}`, "[1:16] [field_sort] unknown field [foo]", ""},
		{`{"sort":{"n":{"mode":"bogus"}}}`, "[1:22] [field_sort] failed to parse field [mode]", "Unknown SortMode [bogus]"},
		{`{"sort":[{"_score":{"mode":"bogus"}}]}`, "[1:21] [_score] unknown field [mode]", ""},
		{`{"sort":[{"é":{"order":"up"}}]}`, "[1:25] [field_sort] failed to parse field [order]",
			"No enum constant org.opensearch.search.sort.SortOrder.UP"},
		{`{"sort":[{"n":{"mode":"MAX","order":"DESC","missing":null,"numeric_type":"LONG"}}]}`, "", ""},
		{`{"sort":[{"n":"up"}]}`, "", ""},
		{`{"sort":[{"_geo_distance":{"p":[0,0],"foo":1}}]}`, "", ""},
	}
	for _, tt := range tests {
		err := CheckSortClauses([]byte(tt.body))
		if tt.reason == "" {
			if err != nil {
				t.Errorf("CheckSortClauses(%s) = %v", tt.body, err)
			}
			continue
		}
		if err == nil || err.Type != "x_content_parse_exception" || err.Reason != tt.reason {
			t.Errorf("CheckSortClauses(%s) = %v, want %s", tt.body, err, tt.reason)
			continue
		}
		cause := ""
		if err.CausedBy != nil {
			cause = err.CausedBy.Reason
		}
		if cause != tt.cause {
			t.Errorf("CheckSortClauses(%s) cause = %q, want %q", tt.body, cause, tt.cause)
		}
	}
	if !SortParsedFirst([]byte(`{"size":1,"sort":[]}`)) || SortParsedFirst([]byte(`{"query":{},"sort":[]}`)) ||
		SortParsedFirst([]byte(`{"size":"x","sort":[]}`)) {
		t.Error("SortParsedFirst")
	}
}
