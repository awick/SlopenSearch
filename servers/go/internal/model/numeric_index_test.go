package model

import "testing"

func TestNumericRangeIndex(t *testing.T) {
	idx := NewIndex("metrics")
	rows := []struct {
		id   string
		vals []any
	}{
		{"a", []any{int64(10)}},
		{"b", []any{int64(50), int64(60)}},
		{"c", []any{int64(25)}},
		{"d", []any{int64(100)}},
	}
	idx.DocValues = map[string]DocFieldValues{}
	for _, r := range rows {
		idx.Docs[r.id] = map[string]any{}
		idx.Order = append(idx.Order, r.id)
		idx.DocValues[r.id] = DocFieldValuesFromMap(map[string][]any{"n": r.vals})
	}
	extract := func(v any) (float64, bool) {
		n, ok := v.(int64)
		return float64(n), ok
	}
	ni := idx.FieldNumericIndex("n", extract)
	if ni == nil {
		t.Fatal("expected non-nil NumericRangeIndex")
	}
	got := ni.QueryRange(20, 70)
	if len(got) != 2 || got[0].ID != "b" || got[1].ID != "c" {
		t.Fatalf("expected [b c] in document order, got %+v", got)
	}
}
