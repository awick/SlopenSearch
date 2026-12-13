package httpapi

import (
	"fmt"
	"math"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"slopensearch/internal/apierr"
)

const (
	defaultBreakerPercent  = 95
	defaultGOMemLimitPct   = 85
	breakerSampleCacheNs   = int64(50 * time.Millisecond)
	breakerGCCooldownNs    = int64(2 * time.Second)
	cgroupV2MemoryMaxPath  = "/sys/fs/cgroup/memory.max"
	cgroupV1MemoryMaxPath  = "/sys/fs/cgroup/memory/memory.limit_in_bytes"
)

// ParseMemoryLimit parses a human-readable byte limit such as "512m", "4gb",
// "8gi", or plain integer bytes. Empty string returns (0, false, nil) to mean
// auto-detect. "0", "off", "none", "false", or "disabled" returns (0, true, nil)
// to explicitly disable the memory circuit breaker.
func ParseMemoryLimit(raw string) (bytes uint64, disabled bool, err error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0, false, nil
	}
	switch s {
	case "0", "off", "none", "false", "disabled":
		return 0, true, nil
	}
	unit := uint64(1)
	suffixes := []struct {
		suf  string
		mult uint64
	}{
		{"tib", 1 << 40}, {"tb", 1 << 40}, {"ti", 1 << 40}, {"t", 1 << 40},
		{"gib", 1 << 30}, {"gb", 1 << 30}, {"gi", 1 << 30}, {"g", 1 << 30},
		{"mib", 1 << 20}, {"mb", 1 << 20}, {"mi", 1 << 20}, {"m", 1 << 20},
		{"kib", 1 << 10}, {"kb", 1 << 10}, {"ki", 1 << 10}, {"k", 1 << 10},
		{"b", 1},
	}
	for _, x := range suffixes {
		if strings.HasSuffix(s, x.suf) {
			s = strings.TrimSpace(strings.TrimSuffix(s, x.suf))
			unit = x.mult
			break
		}
	}
	if s == "" {
		return 0, false, fmt.Errorf("invalid memory limit %q", raw)
	}
	if n, err := strconv.ParseUint(s, 10, 64); err == nil {
		if n == 0 {
			return 0, true, nil
		}
		if n > math.MaxUint64/unit {
			return 0, false, fmt.Errorf("memory limit %q overflows uint64", raw)
		}
		return n * unit, false, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0, false, fmt.Errorf("invalid memory limit %q", raw)
	}
	if f == 0 {
		return 0, true, nil
	}
	val := f * float64(unit)
	if val >= float64(math.MaxUint64) {
		return 0, false, fmt.Errorf("memory limit %q overflows uint64", raw)
	}
	return uint64(val), false, nil
}

// detectCgroupMemoryLimit returns the container memory limit from cgroup v2 or
// cgroup v1 when finite and smaller than hostTotal.
func detectCgroupMemoryLimit(hostTotal uint64, readFile func(string) ([]byte, error)) (uint64, bool) {
	for _, path := range []string{cgroupV2MemoryMaxPath, cgroupV1MemoryMaxPath} {
		b, err := readFile(path)
		if err != nil {
			continue
		}
		s := strings.TrimSpace(string(b))
		if s == "" || s == "max" {
			continue
		}
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil || n == 0 {
			continue
		}
		// cgroup v1 uses a huge sentinel value (e.g. ~2^63) when unlimited.
		if hostTotal > 0 && n >= hostTotal {
			continue
		}
		if n >= 1<<60 {
			continue
		}
		return n, true
	}
	return 0, false
}

// detectSystemMemoryLimit returns the effective memory ceiling for the process
// and whether it came from an explicit runtime/container limit (GOMEMLIMIT or
// cgroup) rather than host total RAM.
func detectSystemMemoryLimit() (limit uint64, constrained bool) {
	if lim := debug.SetMemoryLimit(-1); lim > 0 && lim < math.MaxInt64 {
		return uint64(lim), true
	}
	hostTotal, _, _, _ := osMemory()
	if cg, ok := detectCgroupMemoryLimit(hostTotal, os.ReadFile); ok {
		return cg, true
	}
	return hostTotal, false
}

// ConfigureRuntimeMemoryLimit sets Go's soft memory limit (GOMEMLIMIT) to 85%
// of the explicit or container cgroup memory limit when GOMEMLIMIT is not
// already configured by the caller. It returns the configured soft limit (0 if
// left unchanged).
func ConfigureRuntimeMemoryLimit(explicitLimit uint64, disabled bool) int64 {
	if disabled {
		return 0
	}
	if cur := debug.SetMemoryLimit(-1); cur > 0 && cur < math.MaxInt64 {
		return 0
	}
	limit := explicitLimit
	if limit == 0 {
		detected, constrained := detectSystemMemoryLimit()
		if !constrained {
			return 0
		}
		limit = detected
	}
	soft := limit * defaultGOMemLimitPct / 100
	if soft == 0 || soft > math.MaxInt64 {
		return 0
	}
	debug.SetMemoryLimit(int64(soft))
	return int64(soft)
}

// currentGoMemoryUsage returns Go's active memory footprint (total mapped minus
// heap pages released back to the OS) using lock-free runtime/metrics so it
// never triggers a stop-the-world pause.
func currentGoMemoryUsage() uint64 {
	samples := [2]metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
	}
	metrics.Read(samples[:])
	var total, released uint64
	if samples[0].Value.Kind() == metrics.KindUint64 {
		total = samples[0].Value.Uint64()
	}
	if samples[1].Value.Kind() == metrics.KindUint64 {
		released = samples[1].Value.Uint64()
	}
	if total > released {
		return total - released
	}
	return total
}

type memoryBreaker struct {
	totalLimitBytes atomic.Uint64
	limitBytes      atomic.Uint64 // 0 disables tripping
	tripped         atomic.Int64
	lastUsage       atomic.Uint64
	lastSampleNs    atomic.Int64
	lastGCNs        atomic.Int64

	usageFn func() uint64
	gcFn    func()
	nowFn   func() int64
}

func newMemoryBreaker() *memoryBreaker {
	b := &memoryBreaker{
		usageFn: currentGoMemoryUsage,
		gcFn:    runtime.GC,
		nowFn:   func() int64 { return time.Now().UnixNano() },
	}
	total, _ := detectSystemMemoryLimit()
	b.configure(total, false)
	if raw := os.Getenv("SLOP_MEMORY_LIMIT"); raw != "" {
		if lim, disabled, err := ParseMemoryLimit(raw); err == nil {
			b.configure(lim, disabled)
		}
	}
	return b
}

func (b *memoryBreaker) configure(totalBytes uint64, disabled bool) {
	if disabled {
		if b.totalLimitBytes.Load() == 0 {
			total, _ := detectSystemMemoryLimit()
			b.totalLimitBytes.Store(total)
		}
		b.limitBytes.Store(0)
		return
	}
	if totalBytes == 0 {
		totalBytes, _ = detectSystemMemoryLimit()
	}
	b.totalLimitBytes.Store(totalBytes)
	b.limitBytes.Store(breakerLimitFromTotal(totalBytes))
}

func breakerLimitFromTotal(total uint64) uint64 {
	if total == 0 {
		return 0
	}
	if raw := strings.TrimSpace(os.Getenv("SLOP_BREAKER_LIMIT")); raw != "" {
		if strings.HasSuffix(raw, "%") {
			if p, err := strconv.ParseFloat(strings.TrimSuffix(raw, "%"), 64); err == nil && p > 0 && p <= 100 {
				return uint64(float64(total) * p / 100.0)
			}
		} else if lim, disabled, err := ParseMemoryLimit(raw); err == nil {
			if disabled {
				return 0
			}
			return lim
		}
	}
	return total * defaultBreakerPercent / 100
}

func (b *memoryBreaker) sampleUsage(force bool) uint64 {
	now := b.nowFn()
	if !force {
		if prev := b.lastSampleNs.Load(); prev > 0 && now-prev < breakerSampleCacheNs {
			return b.lastUsage.Load()
		}
	}
	u := b.usageFn()
	b.lastUsage.Store(u)
	b.lastSampleNs.Store(now)
	return u
}

func (b *memoryBreaker) totalMemory() uint64 {
	if v := b.totalLimitBytes.Load(); v > 0 {
		return v
	}
	v, _ := detectSystemMemoryLimit()
	return v
}

func (b *memoryBreaker) stats() (limitBytes, estimatedBytes, tripped int64) {
	lim := b.limitBytes.Load()
	if lim == 0 {
		lim = b.totalMemory() * defaultBreakerPercent / 100
	}
	used := b.sampleUsage(false)
	return int64(lim), int64(used), b.tripped.Load()
}

// isBreakerExempt keeps read-only inspection, health checks, and deletion/cleanup
// endpoints always available so an operator can diagnose and free memory even
// when the circuit breaker is tripped.
func isBreakerExempt(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodDelete, http.MethodOptions:
		return true
	}
	path := r.URL.Path
	if path == "" || path == "/" {
		return true
	}
	for _, seg := range strings.Split(strings.Trim(path, "/"), "/") {
		switch seg {
		case "_cluster", "_nodes", "_cat", "_tasks", "_delete_by_query",
			"_flush", "_refresh", "_forcemerge", "_close":
			return true
		}
	}
	if strings.Contains(path, "/_cache/clear") {
		return true
	}
	return false
}

// check enforces the parent memory circuit breaker on memory-allocating requests.
// When memory is above the limit, it runs at most one rate-limited GC cycle
// before rejecting with HTTP 429 circuit_breaking_exception.
func (b *memoryBreaker) check(r *http.Request) *apierr.Error {
	if b == nil {
		return nil
	}
	limit := b.limitBytes.Load()
	if limit == 0 || isBreakerExempt(r) {
		return nil
	}
	var extra uint64
	if r.ContentLength > 0 {
		extra = uint64(r.ContentLength)
	}
	used := b.sampleUsage(extra >= 64<<10)
	if used+extra < limit {
		return nil
	}
	// Re-check with a fresh sample and at most one rate-limited GC pass to
	// avoid false trips from uncollected garbage.
	now := b.nowFn()
	lastGC := b.lastGCNs.Load()
	if now-lastGC >= breakerGCCooldownNs && b.lastGCNs.CompareAndSwap(lastGC, now) {
		b.gcFn()
	}
	used = b.sampleUsage(true)
	if used+extra < limit {
		return nil
	}
	b.tripped.Add(1)
	wanted := used + extra
	return &apierr.Error{
		Type:   "circuit_breaking_exception",
		Status: http.StatusTooManyRequests,
		Reason: fmt.Sprintf(
			"[parent] Data too large, data for [<http_request>] would be [%d/%s], which is larger than the limit of [%d/%s]",
			wanted, byteSize(int64(wanted)), limit, byteSize(int64(limit)),
		),
		Fields: map[string]any{
			"bytes_wanted": int64(wanted),
			"bytes_limit":  int64(limit),
			"durability":   "PERMANENT",
		},
	}
}
