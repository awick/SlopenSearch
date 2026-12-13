package httpapi

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

func buildGeonamesBulkPayload(n int, startID int) []byte {
	var buf bytes.Buffer
	buf.Grow(n * 260)
	for i := 0; i < n; i++ {
		id := startID + i
		fmt.Fprintf(&buf, `{"index":{"_index":"geonames","_id":"%d"}}`+"\n", id)
		fmt.Fprintf(&buf,
			`{"geonameid":%d,"name":"City %d","asciiname":"City %d","country_code":"US","feature_class":"P","feature_code":"PPL","population":%d,"elevation":%d,"location":{"lat":%.4f,"lon":%.4f}}`+"\n",
			id, id, id, (id%100000)*10, id%3000, 35.0+float64(id%1000)*0.01, -110.0+float64(id%1000)*0.01,
		)
	}
	return buf.Bytes()
}

func setupGeonamesIndex(tb testing.TB, s *Server) {
	tb.Helper()
	mappingBody := `{
		"settings": {"number_of_shards": 1, "number_of_replicas": 0},
		"mappings": {
			"properties": {
				"geonameid": {"type": "long"},
				"name": {"type": "text"},
				"asciiname": {"type": "text"},
				"country_code": {"type": "keyword"},
				"feature_class": {"type": "keyword"},
				"feature_code": {"type": "keyword"},
				"population": {"type": "long"},
				"elevation": {"type": "integer"},
				"location": {"type": "geo_point"}
			}
		}
	}`
	req := httptest.NewRequest(http.MethodPut, "/geonames", strings.NewReader(mappingBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		tb.Fatalf("create index failed: %d %s", rec.Code, rec.Body.String())
	}
}

func BenchmarkBulkIndexGeonames(b *testing.B) {
	const batchSize = 500
	payload := buildGeonamesBulkPayload(batchSize, 1)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		s := NewServer()
		s.SetMemoryLimit(0, true)
		setupGeonamesIndex(b, s)
		b.StartTimer()

		req := httptest.NewRequest(http.MethodPost, "/_bulk", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/x-ndjson")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("bulk failed: %d %s", rec.Code, rec.Body.String())
		}
	}
}

func TestBulkIndexGeonamesMemoryReport(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping memory report in short mode")
	}
	const batches = 20
	const batchSize = 500 // 10,000 docs total
	s := NewServer()
	s.SetMemoryLimit(0, true)
	setupGeonamesIndex(t, s)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	for i := 0; i < batches; i++ {
		payload := buildGeonamesBulkPayload(batchSize, i*batchSize+1)
		req := httptest.NewRequest(http.MethodPost, "/_bulk", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/x-ndjson")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("bulk batch %d failed: %d %s", i, rec.Code, rec.Body.String())
		}
	}

	runtime.GC()
	runtime.ReadMemStats(&after)
	live := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if live < 0 {
		live = int64(after.HeapAlloc)
	}
	t.Logf("10k geonames docs live heap delta: %.2f MiB (%.0f bytes/doc)", float64(live)/(1<<20), float64(live)/float64(batches*batchSize))
}

func BenchmarkTermsAggGeonames(b *testing.B) {
	s := NewServer()
	s.SetMemoryLimit(0, true)
	setupGeonamesIndex(b, s)
	for i := 0; i < 20; i++ {
		payload := buildGeonamesBulkPayload(500, i*500+1)
		req := httptest.NewRequest(http.MethodPost, "/_bulk", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/x-ndjson")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("bulk failed: %d", rec.Code)
		}
	}
	reqRefresh := httptest.NewRequest(http.MethodPost, "/geonames/_refresh", nil)
	s.ServeHTTP(httptest.NewRecorder(), reqRefresh)

	query := []byte(`{"size":0,"aggs":{"countries":{"terms":{"field":"country_code","size":10}}}}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/geonames/_search?request_cache=false", bytes.NewReader(query))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("search failed: %d %s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkCardinalityAggGeonames(b *testing.B) {
	s := NewServer()
	s.SetMemoryLimit(0, true)
	setupGeonamesIndex(b, s)
	for i := 0; i < 20; i++ {
		payload := buildGeonamesBulkPayload(500, i*500+1)
		req := httptest.NewRequest(http.MethodPost, "/_bulk", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/x-ndjson")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("bulk failed: %d", rec.Code)
		}
	}
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/geonames/_refresh", nil))

	query := []byte(`{"size":0,"aggs":{"unique_ids":{"cardinality":{"field":"geonameid","precision_threshold":40000}}}}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/geonames/_search?request_cache=false", bytes.NewReader(query))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("search failed: %d %s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkStatsAggGeonames(b *testing.B) {
	s := NewServer()
	s.SetMemoryLimit(0, true)
	setupGeonamesIndex(b, s)
	for i := 0; i < 20; i++ {
		payload := buildGeonamesBulkPayload(500, i*500+1)
		req := httptest.NewRequest(http.MethodPost, "/_bulk", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/x-ndjson")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("bulk failed: %d", rec.Code)
		}
	}
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/geonames/_refresh", nil))

	query := []byte(`{"size":0,"aggs":{"pop_stats":{"stats":{"field":"population"}},"elev_avg":{"avg":{"field":"elevation"}}}}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/geonames/_search?request_cache=false", bytes.NewReader(query))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("search failed: %d %s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkPercentilesAggGeonames(b *testing.B) {
	s := NewServer()
	s.SetMemoryLimit(0, true)
	setupGeonamesIndex(b, s)
	for i := 0; i < 20; i++ {
		payload := buildGeonamesBulkPayload(500, i*500+1)
		req := httptest.NewRequest(http.MethodPost, "/_bulk", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/x-ndjson")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("bulk failed: %d", rec.Code)
		}
	}
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/geonames/_refresh", nil))

	query := []byte(`{"size":0,"aggs":{"pop_pct":{"percentiles":{"field":"population","percents":[50,95,99]}},"pop_ranks":{"percentile_ranks":{"field":"population","values":[1000,50000]}}}}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/geonames/_search?request_cache=false", bytes.NewReader(query))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("search failed: %d %s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkSortPopulationGeonames(b *testing.B) {
	s := NewServer()
	s.SetMemoryLimit(0, true)
	setupGeonamesIndex(b, s)
	for i := 0; i < 20; i++ {
		payload := buildGeonamesBulkPayload(500, i*500+1)
		req := httptest.NewRequest(http.MethodPost, "/_bulk", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/x-ndjson")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("bulk failed: %d", rec.Code)
		}
	}
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/geonames/_refresh", nil))

	query := []byte(`{"size":10,"sort":[{"population":"desc"},{"geonameid":"asc"}]}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/geonames/_search?request_cache=false", bytes.NewReader(query))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("search failed: %d %s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkSearchAfterPopulationGeonames(b *testing.B) {
	s := NewServer()
	s.SetMemoryLimit(0, true)
	setupGeonamesIndex(b, s)
	for i := 0; i < 20; i++ {
		payload := buildGeonamesBulkPayload(500, i*500+1)
		req := httptest.NewRequest(http.MethodPost, "/_bulk", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/x-ndjson")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("bulk failed: %d", rec.Code)
		}
	}
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/geonames/_refresh", nil))

	query := []byte(`{"size":10,"sort":[{"population":"asc"},{"geonameid":"asc"}],"search_after":[50000,5000]}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/geonames/_search?request_cache=false", bytes.NewReader(query))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("search failed: %d %s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkGeonamesQueries(b *testing.B) {
	s := NewServer()
	s.SetMemoryLimit(0, true)
	setupGeonamesIndex(b, s)
	for i := 0; i < 20; i++ {
		payload := buildGeonamesBulkPayload(500, i*500+1)
		req := httptest.NewRequest(http.MethodPost, "/_bulk", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/x-ndjson")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("bulk failed: %d", rec.Code)
		}
	}
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/geonames/_refresh", nil))

	cases := []struct {
		name  string
		query string
	}{
		{"term_keyword", `{"size":10,"query":{"term":{"country_code":"US"}}}`},
		{"phrase", `{"size":10,"query":{"match_phrase":{"name":"City 5000"}}}`},
		{"range_pop", `{"size":10,"query":{"range":{"population":{"gte":500000,"lte":600000}}}}`},
		{"geo_dist", `{"size":10,"query":{"geo_distance":{"distance":"50km","location":{"lat":36.0,"lon":-109.0}}}}`},
		{"field_value_func", `{"size":10,"query":{"function_score":{"query":{"match_all":{}},"field_value_factor":{"field":"population","modifier":"log1p","missing":1}}}}`},
		{"histogram_agg", `{"size":0,"aggs":{"pop_hist":{"histogram":{"field":"population","interval":100000}}}}`},
		{"range_agg", `{"size":0,"aggs":{"pop_ranges":{"range":{"field":"population","ranges":[{"to":100000},{"from":100000,"to":500000},{"from":500000}]}}}}`},
		{"decay_geo_gauss", `{"size":10,"query":{"function_score":{"query":{"match_all":{}},"gauss":{"location":{"origin":"36.0,-109.0","scale":"50km","offset":"5km","decay":0.5}}}}}`},
		{"painless_static", `{"size":10,"query":{"match_all":{}},"script_fields":{"calc":{"script":{"lang":"painless","source":"doc['population'].value * 2 + 1"}}}}`},
		{"field_value_script", `{"size":10,"query":{"script_score":{"query":{"match_all":{}},"script":{"lang":"painless","source":"Math.log1p(doc['population'].value)"}}}}`},
	}
	for _, tc := range cases {
		q := []byte(tc.query)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				req := httptest.NewRequest(http.MethodPost, "/geonames/_search?request_cache=false", bytes.NewReader(q))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("%s failed: %d %s", tc.name, rec.Code, rec.Body.String())
				}
			}
		})
	}
}
