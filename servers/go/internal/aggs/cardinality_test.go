package aggs

import (
	"reflect"
	"strconv"
	"testing"

	"slopensearch/internal/model"
)

func TestCardinalitySparseGrowthAndDensePromotion(t *testing.T) {
	sketch := newCardinalitySketch(16, true)
	limit := (1 << sketch.precision) * 3 / 16
	for i := 0; i <= limit; i++ {
		hash := uint64(i)<<(64-sketch.precision) | uint64(i%2)<<(63-sketch.precision)
		sketch.add(hash)
		sketch.add(hash)
		if i < limit && (sketch.registers != nil || sketch.count() != i+1) {
			t.Fatalf("after %d unique hashes, want a sparse sketch counting %d, got %d", i+1, i+1, sketch.count())
		}
	}
	if sketch.registers == nil {
		t.Fatal("sketch did not promote to dense registers after exceeding its sparse limit")
	}
	for i := 0; i <= limit; i++ {
		want := uint8(65 - sketch.precision)
		if i%2 == 1 {
			want = 1
		}
		if got := sketch.registers[i]; got != want {
			t.Errorf("register %d = %d, want %d", i, got, want)
		}
	}
}

func TestDirectCardinalityMatchesGeneral(t *testing.T) {
	idx := model.NewIndex("card")
	idx.Mappings["properties"] = map[string]any{
		"num":  map[string]any{"type": "long"},
		"flt":  map[string]any{"type": "double"},
		"kw":   map[string]any{"type": "keyword"},
		"loc":  map[string]any{"type": "geo_point"},
	}
	idx.FieldTypes = map[string]string{
		"num": "long", "flt": "double", "kw": "keyword", "loc": "geo_point",
	}
	idx.DocValues = make(map[string]model.DocFieldValues)
	hits := make([]Hit, 100)
	for i := range hits {
		id := strconv.Itoa(i)
		idx.Order = append(idx.Order, id)
		doc := map[string]any{}
		idx.Docs[id] = doc
		dv := map[string][]any{}
		switch i % 5 {
		case 0:
			dv["num"] = []any{int64(i / 5)}
			dv["flt"] = []any{float64(i/5) + 0.5}
			dv["kw"] = []any{"k" + strconv.Itoa(i%7)}
			dv["loc"] = []any{model.GeoPoint{Lat: float64(i % 4), Lon: float64(i % 3)}}
		case 1:
			// multi-valued fallback
			dv["num"] = []any{int64(i), int64(i + 1000)}
			dv["flt"] = []any{float64(i), float64(i) + 0.25}
			dv["kw"] = []any{"a", "b"}
		case 2:
			// missing values
		default:
			dv["num"] = []any{int64(i % 13)}
			dv["flt"] = []any{float64(i % 11)}
			dv["kw"] = []any{"k" + strconv.Itoa(i%9)}
			dv["loc"] = []any{model.GeoPoint{Lat: float64(i % 5), Lon: float64(i % 5)}}
		}
		idx.DocValues[id] = model.DocFieldValuesFromMap(dv)
		hits[i] = Hit{Idx: idx, ID: id, Doc: doc, Ordinal: i + 1}
	}

	cases := []map[string]any{
		{"c": map[string]any{"cardinality": map[string]any{"field": "num", "precision_threshold": 1000}}},
		{"c": map[string]any{"cardinality": map[string]any{"field": "num", "missing": -1}}},
		{"c": map[string]any{"cardinality": map[string]any{"field": "flt", "missing": -1.5}}},
		{"c": map[string]any{"cardinality": map[string]any{"field": "kw", "missing": "NONE"}}},
		{"c": map[string]any{"cardinality": map[string]any{"field": "loc"}}},
	}
	for _, agg := range cases {
		if !canDirectCardinality(agg, hits, idx, "") {
			t.Fatalf("expected direct cardinality for %v", agg)
		}
		got, err := Evaluate(agg, hits, idx, "", false)
		if err != nil {
			t.Fatalf("direct eval %v: %v", agg, err)
		}
		want, err := evalOneAgg("c", agg["c"].(map[string]any), aggDocs(hits, idx, ""), idx, "", false)
		if err != nil {
			t.Fatalf("general eval %v: %v", agg, err)
		}
		if !reflect.DeepEqual(got["c"], want) {
			t.Fatalf("agg %v: got %v, want %v", agg, got["c"], want)
		}
	}
}
