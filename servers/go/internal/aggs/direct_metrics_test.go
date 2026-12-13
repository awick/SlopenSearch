package aggs

import (
	"reflect"
	"strconv"
	"testing"

	"slopensearch/internal/model"
)

func TestDirectMetricsMatchGeneral(t *testing.T) {
	idx := model.NewIndex("metrics")
	idx.Mappings["properties"] = map[string]any{
		"pop":  map[string]any{"type": "long"},
		"rate": map[string]any{"type": "double"},
		"tag":  map[string]any{"type": "keyword"},
	}
	idx.FieldTypes = map[string]string{"pop": "long", "rate": "double", "tag": "keyword"}
	idx.DocValues = make(map[string]model.DocFieldValues)
	hits := make([]Hit, 120)
	for i := range hits {
		id := strconv.Itoa(i)
		idx.Order = append(idx.Order, id)
		doc := map[string]any{}
		idx.Docs[id] = doc
		dv := map[string][]any{}
		switch i % 5 {
		case 0:
			dv["pop"] = []any{int64(i * 10)}
			dv["rate"] = []any{float64(i) * 0.25}
			dv["tag"] = []any{"a"}
		case 1:
			// multi-valued fallback
			dv["pop"] = []any{int64(i), int64(i + 5)}
			dv["rate"] = []any{1.5, 2.5}
			dv["tag"] = []any{"a", "b"}
		case 2:
			// missing values
		default:
			dv["pop"] = []any{int64(i % 17)}
			dv["rate"] = []any{float64(i%11) + 0.5}
			dv["tag"] = []any{"c"}
		}
		idx.DocValues[id] = model.DocFieldValuesFromMap(dv)
		hits[i] = Hit{Idx: idx, ID: id, Doc: doc, Ordinal: i + 1}
	}

	aggsSpec := map[string]any{
		"s":    map[string]any{"sum": map[string]any{"field": "pop", "missing": 3}},
		"mn":   map[string]any{"min": map[string]any{"field": "rate", "missing": -1.0}},
		"mx":   map[string]any{"max": map[string]any{"field": "pop"}},
		"av":   map[string]any{"avg": map[string]any{"field": "rate", "format": "0.00"}},
		"st":   map[string]any{"stats": map[string]any{"field": "pop", "missing": 1}},
		"es":   map[string]any{"extended_stats": map[string]any{"field": "rate", "sigma": 1.5}},
		"vc1":   map[string]any{"value_count": map[string]any{"field": "pop", "missing": 0}},
		"vc2":   map[string]any{"value_count": map[string]any{"field": "tag", "missing": "none"}},
		"card":  map[string]any{"cardinality": map[string]any{"field": "pop"}},
		"pct":   map[string]any{"percentiles": map[string]any{"field": "pop", "percents": []any{50, 95}, "missing": 1}},
		"pcth":  map[string]any{"percentiles": map[string]any{"field": "pop", "hdr": map[string]any{"number_of_significant_value_digits": 3}, "keyed": false}},
		"ranks": map[string]any{"percentile_ranks": map[string]any{"field": "rate", "values": []any{1.0, 5.0}, "missing": 0.0}},
		"hist":  map[string]any{"histogram": map[string]any{"field": "pop", "interval": 100, "missing": 0}},
		"rng":   map[string]any{"range": map[string]any{"field": "pop", "ranges": []any{map[string]any{"to": 50}, map[string]any{"from": 50, "to": 500}, map[string]any{"from": 500}}}},
	}
	if !canDirectMetrics(aggsSpec, hits, idx, "") {
		t.Fatal("expected canDirectMetrics to be true")
	}
	got, err := Evaluate(aggsSpec, hits, idx, "", false)
	if err != nil {
		t.Fatalf("direct Evaluate failed: %v", err)
	}
	docs := aggDocs(hits, idx, "")
	for name, raw := range aggsSpec {
		want, err := evalOneAgg(name, raw.(map[string]any), docs, idx, "", false)
		if err != nil {
			t.Fatalf("general evalOneAgg(%s) failed: %v", name, err)
		}
		if !reflect.DeepEqual(got[name], want) {
			t.Fatalf("agg %s mismatch:\ngot:  %#v\nwant: %#v", name, got[name], want)
		}
	}
}
