package model

import "testing"

func TestGeoPointIndexQueryBox(t *testing.T) {
	idx := NewIndex("places")
	type pt struct{ lat, lon float64 }
	docs := []struct {
		id  string
		pts []pt
	}{
		{"paris", []pt{{48.8566, 2.3522}}},
		{"west", []pt{{0.0, -179.7}}},
		{"east", []pt{{0.0, 179.7}}},
		{"multi", []pt{{10.0, 10.0}, {48.9, 2.4}}},
		{"pole", []pt{{89.5, 180.0}}},
	}
	for _, d := range docs {
		idx.Docs[d.id] = map[string]any{}
		idx.Order = append(idx.Order, d.id)
		vals := make([]any, 0, len(d.pts))
		for _, p := range d.pts {
			vals = append(vals, map[string]any{"lat": p.lat, "lon": p.lon})
		}
		if idx.DocValues == nil {
			idx.DocValues = map[string]DocFieldValues{}
		}
		idx.DocValues[d.id] = DocFieldValuesFromMap(map[string][]any{"loc": vals})
	}
	extract := func(v any) (float64, float64, bool) {
		m, ok := v.(map[string]any)
		if !ok {
			return 0, 0, false
		}
		lat, ok1 := m["lat"].(float64)
		lon, ok2 := m["lon"].(float64)
		return lat, lon, ok1 && ok2
	}
	g := idx.FieldGeoIndex("loc", extract)
	if g == nil {
		t.Fatal("expected non-nil GeoPointIndex")
	}

	// Regular box around Paris (should match paris and multi, deduplicated, in document order).
	got := g.QueryBox(48.0, 49.5, 1.0, 3.0)
	if len(got) != 2 || got[0].ID != "paris" || got[1].ID != "multi" {
		t.Fatalf("unexpected Paris box hits: %+v", got)
	}

	// Dateline-crossing box (west=179, east=-179).
	dateline := g.QueryBox(-1.0, 1.0, 179.0, -179.0)
	if len(dateline) != 2 || dateline[0].ID != "west" || dateline[1].ID != "east" {
		t.Fatalf("unexpected dateline box hits: %+v", dateline)
	}
}
