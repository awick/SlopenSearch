package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseMemoryLimit(t *testing.T) {
	tests := []struct {
		raw      string
		want     uint64
		disabled bool
		wantErr  bool
	}{
		{"", 0, false, false},
		{"0", 0, true, false},
		{"off", 0, true, false},
		{"none", 0, true, false},
		{"disabled", 0, true, false},
		{"1024", 1024, false, false},
		{"512k", 512 << 10, false, false},
		{"256mb", 256 << 20, false, false},
		{"4g", 4 << 30, false, false},
		{"1.5gi", uint64(1.5 * float64(1<<30)), false, false},
		{"bogus", 0, false, true},
		{"-10m", 0, false, true},
	}
	for _, tc := range tests {
		got, dis, err := ParseMemoryLimit(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseMemoryLimit(%q) err=%v, wantErr=%v", tc.raw, err, tc.wantErr)
			continue
		}
		if got != tc.want || dis != tc.disabled {
			t.Errorf("ParseMemoryLimit(%q) = (%d, %v), want (%d, %v)", tc.raw, got, dis, tc.want, tc.disabled)
		}
	}
}

func TestDetectCgroupMemoryLimit(t *testing.T) {
	host := uint64(32 << 30)
	// cgroup v2 finite limit
	got, ok := detectCgroupMemoryLimit(host, func(path string) ([]byte, error) {
		if path == cgroupV2MemoryMaxPath {
			return []byte("8589934592\n"), nil
		}
		return nil, errors.New("not found")
	})
	if !ok || got != 8<<30 {
		t.Fatalf("expected 8GiB from cgroup v2, got (%d, %v)", got, ok)
	}
	// cgroup v2 "max" falls through to cgroup v1
	got, ok = detectCgroupMemoryLimit(host, func(path string) ([]byte, error) {
		if path == cgroupV2MemoryMaxPath {
			return []byte("max\n"), nil
		}
		if path == cgroupV1MemoryMaxPath {
			return []byte("4294967296\n"), nil
		}
		return nil, errors.New("not found")
	})
	if !ok || got != 4<<30 {
		t.Fatalf("expected 4GiB from cgroup v1, got (%d, %v)", got, ok)
	}
	// sentinel / unlimited ignored
	if got, ok = detectCgroupMemoryLimit(host, func(path string) ([]byte, error) {
		return []byte("9223372036854771712\n"), nil
	}); ok || got != 0 {
		t.Fatalf("expected unlimited sentinel to be ignored, got (%d, %v)", got, ok)
	}
}

func TestMemoryBreakerTripsWith429AndAllowsRecovery(t *testing.T) {
	s := NewServer()
	now := int64(10_000_000_000)
	usage := uint64(980 << 20)
	gcCalls := 0

	s.breaker.usageFn = func() uint64 { return usage }
	s.breaker.gcFn = func() { gcCalls++ }
	s.breaker.nowFn = func() int64 { return now }
	s.SetMemoryLimit(1<<30, false) // 1 GiB -> 95% breaker = ~972.8 MiB

	// POST /_bulk should trip with 429 circuit_breaking_exception.
	req := httptest.NewRequest(http.MethodPost, "/_bulk", strings.NewReader(`{"index":{"_index":"t","_id":"1"}}`+"\n"+`{"a":1}`+"\n"))
	req.Header.Set("Content-Type", "application/x-ndjson")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d: %s", rec.Code, rec.Body.String())
	}
	if gcCalls != 1 {
		t.Fatalf("expected 1 GC attempt before tripping, got %d", gcCalls)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json response: %v", err)
	}
	errObj, _ := body["error"].(map[string]any)
	if errObj["type"] != "circuit_breaking_exception" {
		t.Fatalf("expected circuit_breaking_exception, got %v", errObj["type"])
	}
	if errObj["durability"] != "PERMANENT" {
		t.Fatalf("expected PERMANENT durability, got %v", errObj["durability"])
	}

	// Second request within GC cooldown does not trigger another GC.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPut, "/t/_doc/1", strings.NewReader(`{"a":1}`))
	req2.Header.Set("Content-Type", "application/json")
	s.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on second write, got %d", rec2.Code)
	}
	if gcCalls != 1 {
		t.Fatalf("expected GC cooldown to suppress second GC, got %d", gcCalls)
	}

	// Inspection (GET /_nodes/stats/breaker) and DELETE must remain allowed.
	recStats := httptest.NewRecorder()
	s.ServeHTTP(recStats, httptest.NewRequest(http.MethodGet, "/_nodes/stats/breaker", nil))
	if recStats.Code != http.StatusOK {
		t.Fatalf("expected 200 on /_nodes/stats/breaker while tripped, got %d", recStats.Code)
	}
	if _, _, tripped := s.breaker.stats(); tripped != 2 {
		t.Fatalf("expected tripped=2, got %d", tripped)
	}

	recDel := httptest.NewRecorder()
	s.ServeHTTP(recDel, httptest.NewRequest(http.MethodDelete, "/nonexistent", nil))
	if recDel.Code == http.StatusTooManyRequests {
		t.Fatalf("DELETE must be exempt from circuit breaker, got 429")
	}

	// If GC frees memory below limit, write succeeds without tripping.
	now += breakerGCCooldownNs + 1
	s.breaker.gcFn = func() {
		gcCalls++
		usage = 500 << 20
	}
	recOK := httptest.NewRecorder()
	reqOK := httptest.NewRequest(http.MethodPut, "/t/_doc/1", strings.NewReader(`{"a":1}`))
	reqOK.Header.Set("Content-Type", "application/json")
	s.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusCreated && recOK.Code != http.StatusOK {
		t.Fatalf("expected write to succeed after GC freed memory, got %d: %s", recOK.Code, recOK.Body.String())
	}
}

func TestMemoryBreakerDisabled(t *testing.T) {
	s := NewServer()
	s.breaker.usageFn = func() uint64 { return 10 << 30 }
	s.SetMemoryLimit(0, true)

	req := httptest.NewRequest(http.MethodPut, "/t/_doc/1", strings.NewReader(`{"a":1}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code == http.StatusTooManyRequests {
		t.Fatalf("disabled breaker should not reject requests")
	}
}
