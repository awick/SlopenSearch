package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBulkSourceDecoderKeepsLinesIndependent(t *testing.T) {
	s := NewServer()
	setupGeonamesIndex(t, s)
	const payload = `{"index":{"_id":"1"}}
{"geonameid":1}
{"index":{"_id":"2"}}
{"geonameid":9223372036854775806}
{"index":{"_id":"3"}}
{"geonameid":
{"update":{"_id":"4"}}
{"doc":{"geonameid":4},"doc_as_upsert":true} {}
{"index":{"_id":"5"}}
{"geonameid":5}
`
	req := httptest.NewRequest(http.MethodPost, "/geonames/_bulk", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.ContentLength = -1
	res := httptest.NewRecorder()
	s.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("bulk returned %d: %s", res.Code, res.Body)
	}
	var result struct {
		Errors bool
		Items  []map[string]struct{ Status int }
	}
	if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	wantStatuses := []int{201, 201, 400, 201, 201}
	if !result.Errors || len(result.Items) != len(wantStatuses) {
		t.Fatalf("unexpected bulk response: %s", res.Body)
	}
	for i, op := range []string{"index", "index", "index", "update", "index"} {
		if got := result.Items[i][op].Status; got != wantStatuses[i] {
			t.Errorf("bulk item %d returned %d, want %d", i+1, got, wantStatuses[i])
		}
	}
	got, _, _ := s.Indices["geonames"].DocValues["2"].Single("geonameid")
	if got != int64(9223372036854775806) {
		t.Errorf("indexed number = %v, want 9223372036854775806", got)
	}
}
