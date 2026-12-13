package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPerIndexWriteDoesNotBlockOtherIndexSearch(t *testing.T) {
	s := NewServer()
	s.SetMemoryLimit(0, true)

	for _, name := range []string{"idx_a", "idx_b"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/"+name, strings.NewReader(`{"settings":{"number_of_shards":1,"number_of_replicas":0}}`))
		req.Header.Set("Content-Type", "application/json")
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("create %s: %d %s", name, rec.Code, rec.Body.String())
		}
		rec2 := httptest.NewRecorder()
		req2 := httptest.NewRequest(http.MethodPut, "/"+name+"/_doc/1?refresh=true", strings.NewReader(`{"title":"hello"}`))
		req2.Header.Set("Content-Type", "application/json")
		s.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusCreated {
			t.Fatalf("index %s: %d %s", name, rec2.Code, rec2.Body.String())
		}
	}

	// Simulate an active write holding idx_a's per-index write lock.
	unlockA := s.lockSingleIndexWrite("idx_a")
	defer unlockA()

	// Search and GET on idx_b must complete without waiting for idx_a.
	done := make(chan error, 1)
	go func() {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/idx_b/_search?request_cache=false", strings.NewReader(`{"query":{"match_all":{}}}`))
		req.Header.Set("Content-Type", "application/json")
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			done <- fmt.Errorf("search idx_b failed: %d %s", rec.Code, rec.Body.String())
			return
		}
		recGet := httptest.NewRecorder()
		s.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/idx_b/_doc/1", nil))
		if recGet.Code != http.StatusOK {
			done <- fmt.Errorf("get idx_b failed: %d %s", recGet.Code, recGet.Body.String())
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("search/get on idx_b blocked while idx_a write lock was held")
	}
}

func TestConcurrentMultiIndexWritesAndReads(t *testing.T) {
	s := NewServer()
	s.SetMemoryLimit(0, true)

	for _, name := range []string{"idx_a", "idx_b"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/"+name, strings.NewReader(`{"settings":{"number_of_shards":1,"number_of_replicas":0}}`))
		req.Header.Set("Content-Type", "application/json")
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("create %s: %d %s", name, rec.Code, rec.Body.String())
		}
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	// Writer on idx_a (single-doc + bulk + update + delete)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/idx_a/_doc/%d", i), strings.NewReader(fmt.Sprintf(`{"n":%d,"tag":"a"}`, i)))
			req.Header.Set("Content-Type", "application/json")
			s.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("idx_a put %d: %d %s", i, rec.Code, rec.Body.String())
				return
			}
			bulk := fmt.Sprintf("{\"index\":{\"_index\":\"idx_a\",\"_id\":\"b%d\"}}\n{\"n\":%d,\"tag\":\"bulk\"}\n", i, i)
			recB := httptest.NewRecorder()
			reqB := httptest.NewRequest(http.MethodPost, "/_bulk", strings.NewReader(bulk))
			reqB.Header.Set("Content-Type", "application/x-ndjson")
			s.ServeHTTP(recB, reqB)
			if recB.Code != http.StatusOK {
				errCh <- fmt.Errorf("idx_a bulk %d: %d", i, recB.Code)
				return
			}
		}
	}()

	// Writer on idx_b
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			bulk := fmt.Sprintf("{\"index\":{\"_index\":\"idx_b\",\"_id\":\"%d\"}}\n{\"n\":%d,\"tag\":\"b\"}\n", i, i)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/_bulk", strings.NewReader(bulk))
			req.Header.Set("Content-Type", "application/x-ndjson")
			s.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("idx_b bulk %d: %d", i, rec.Code)
				return
			}
		}
	}()

	// Concurrent searcher on idx_b
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/idx_b/_search?request_cache=false", strings.NewReader(`{"query":{"match_all":{}},"aggs":{"t":{"terms":{"field":"tag.keyword"}}}}`))
			req.Header.Set("Content-Type", "application/json")
			s.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("idx_b search %d: %d %s", i, rec.Code, rec.Body.String())
				return
			}
		}
	}()

	// Concurrent cluster/cat/stats reader
	wg.Add(1)
	go func() {
		defer wg.Done()
		paths := []string{"/_cat/indices?format=json", "/_nodes/stats/indices", "/_cluster/health"}
		for i := 0; i < 30; i++ {
			p := paths[i%len(paths)]
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("GET %s: %d %s", p, rec.Code, rec.Body.String())
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
