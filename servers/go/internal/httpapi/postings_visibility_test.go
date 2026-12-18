package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestKeywordPostingsFollowRefresh(t *testing.T) {
	s := NewServer()
	request := func(method, path, body string) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if strings.Contains(path, "/_bulk") {
			r.Header.Set("Content-Type", "application/x-ndjson")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code >= 300 {
			t.Fatalf("%s %s: HTTP %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	assertCount := func(term string, want int) {
		t.Helper()
		body := `{"query":{"term":{"tag":"` + term + `"}}}`
		var searchResult struct {
			Hits struct {
				Total struct{ Value int }
			}
		}
		if err := json.Unmarshal(request("POST", "/items/_search?request_cache=false", body), &searchResult); err != nil {
			t.Fatal(err)
		}
		var countResult struct{ Count int }
		if err := json.Unmarshal(request("POST", "/items/_count", body), &countResult); err != nil {
			t.Fatal(err)
		}
		if searchResult.Hits.Total.Value != want || countResult.Count != want {
			t.Fatalf("tag %q: search = %d, count = %d, want %d", term, searchResult.Hits.Total.Value, countResult.Count, want)
		}
	}
	request("PUT", "/items", `{"settings":{"refresh_interval":"-1"},"mappings":{"properties":{"tag":{"type":"keyword"}}}}`)
	request("POST", "/items/_bulk?refresh=true", "{\"index\":{\"_id\":\"1\"}}\n{\"tag\":\"red\"}\n{\"index\":{\"_id\":\"2\"}}\n{\"tag\":\"green\"}\n")
	assertCount("red", 1)
	request("POST", "/items/_update/1", `{"doc":{"tag":"blue"}}`)
	assertCount("red", 1)
	assertCount("blue", 0)
	request("POST", "/items/_refresh", "")
	assertCount("red", 0)
	assertCount("blue", 1)
	request("DELETE", "/items/_doc/1", "")
	assertCount("blue", 1)
	request("POST", "/items/_refresh", "")
	assertCount("blue", 0)
	assertCount("green", 1)
	var bulk strings.Builder
	for id := 2; id < 10; id++ {
		bulk.WriteString(`{"index":{"_id":"` + strconv.Itoa(id) + `"}}` + "\n")
		bulk.WriteString("{\"tag\":\"blue\"}\n")
	}
	request("POST", "/items/_bulk", bulk.String())
	assertCount("green", 1)
	assertCount("blue", 0)
	request("POST", "/items/_refresh", "")
	assertCount("green", 0)
	assertCount("blue", 8)
}
