# Go Server Performance Parity Log (`servers/go` vs `servers/rust`)

Goal: bring `servers/go` within ≤15% of `servers/rust` on p50/p95 latency across search/aggs/bulk and ≤25% on RAM, with 100% OpenSearch 3.9 compatibility.

Benchmark configuration: `make bench TARGETS=go,rust SIZE=small` (100,000 text docs, 20,000 × 128-dim vectors, Docker `--cpus 4 --memory 8g`).

---

## Summary Progress Table (`SIZE=small`)

| Workload | Metric | Rust (baseline) | Go Baseline (`a628f6d`) | Go Iter 1 | Iter 1 vs Baseline | Go Iter 1 vs Rust |
|---|---|---:|---:|---:|---:|---:|
| `index_text` | docs/s | 16,744 | 23,500 | 23,025 | -2% | **1.38x faster** |
| `index_vectors` | docs/s | 11,321 | 12,432 | 12,802 | +3% | **1.13x faster** |
| `search_match` | p50 ms (ops/s) | 0.52 (6,769/s) | 12,314.9 (0.3/s) | 216.4 (11.5/s) | **57x faster** | 416x slower |
| `search_match_frequent` | p50 ms (ops/s) | 3.04 (1,240/s) | 12,824.8 (0.3/s) | 6,396.1 (0.6/s) | **2.0x faster** | 2,104x slower |
| `search_match_and` | p50 ms (ops/s) | 0.62 (5,931/s) | 18,082.0 (0.2/s) | 160.5 (18.0/s) | **113x faster** | 259x slower |
| `search_multi_match` | p50 ms (ops/s) | 12.72 (214/s) | 2,478.1 (1.6/s) | 35.6 (70.9/s) | **70x faster** | 2.8x slower |
| `search_bool` | p50 ms (ops/s) | 2.94 (1,289/s) | 13,174.9 (0.3/s) | 7.54 (248.5/s) | **1,747x faster** | 2.6x slower |
| `search_filter_term_range` | p50 ms (ops/s) | 0.93 (3,580/s) | 125.7 (26.6/s) | 13.85 (155.3/s) | **9.1x faster** | 14.9x slower |
| `search_geo_distance` | p50 ms (ops/s) | 7.97 (470/s) | 148.5 (23.8/s) | **0.76 (4,855/s)** | **195x faster** | **10.5x faster** |
| `search_sort_price` | p50 ms (ops/s) | 2.58 (1,335/s) | 15.7 (193.8/s) | 16.4 (186.8/s) | ~0% | 6.4x slower |
| `search_sort_date` | p50 ms (ops/s) | 0.86 (4,172/s) | 12,525.0 (0.3/s) | 232.1 (13.0/s) | **54x faster** | 270x slower |
| `search_agg_terms` | p50 ms (ops/s) | 0.19 (19,686/s) | 11,985.5 (0.4/s) | **0.17 (12,725/s)** | **70,500x faster** | **1.12x faster** |
| `search_agg_date_histogram` | p50 ms (ops/s) | 0.48 (7,709/s) | 0.19 (17,477/s) | **0.19 (17,594/s)** | ~0% | **2.5x faster** |
| `search_agg_metrics` | p50 ms (ops/s) | 0.18 (13,756/s) | 446.4 (9.1/s) | 465.7 (8.7/s) | ~0% | 2,587x slower |
| `search_highlight` | p50 ms (ops/s) | 1.42 (2,325/s) | 11,970.9 (0.3/s) | 181.1 (15.7/s) | **66x faster** | 128x slower |
| `search_deep_from` | p50 ms (ops/s) | 16.04 (245/s) | 12,979.5 (0.3/s) | 7,647.7 (0.5/s) | **1.7x faster** | 477x slower |
| `search_search_after` | p50 ms (ops/s) | 3.19 (1,004/s) | 20.3 (137.0/s) | 22.3 (137.5/s) | ~0% | 7.0x slower |
| `search_knn` | p50 ms (ops/s) | 87.21 (46/s) | 6.06 (422.6/s) | **6.35 (422.9/s)** | ~0% | **13.7x faster** |
| `search_knn_filter` | p50 ms (ops/s) | 118.17 (33/s) | 22.88 (136.9/s) | **23.84 (131.8/s)** | ~0% | **5.0x faster** |
| `mixed_rw` (read) | p50 ms (ops/s) | 119.74 (35.9/s) | 15,714.7 (0.5/s) | 4,182.7 (2.4/s) | **3.8x faster** | 34.9x slower |
| Peak RAM (search) | MiB | 2,306 | 3,415 | 2,705 | **-710 MiB (-21%)** | +17% |
| Peak RAM (`mixed_rw`) | MiB | 2,354 | 3,394 | 2,826 | **-568 MiB (-17%)** | +20% |

---

## Iteration Log

### Iteration 1 — Compact `int32` Postings + Text `match`/`multi_match`/`bool` Candidate Narrowing
- **Baseline results**: `bench/results/20261213-135841`
- **pprof findings**: On `search_match` (50k docs), 92.9% of allocations (18.1 GB in 5s) and 76% of CPU (GC) + 21% CPU (`evalMatch` -> `AnalyzeDocField` -> `lucene.uaxStandardTokensUTF16`) came from scanning all 100k docs on every `match` / `multi_match` / `bool` query because `CandidateDocs` lacked text `match`, `multi_match`, and non-keyword `bool` narrowing, and `maxPostings = 4 << 20` was below the ~7.9M postings of `body`.
- **Change**:
  - `servers/go/internal/model/postings.go`: replaced `map[string][]Posting` (24B + string pointer per posting) with pointer-free `map[string][]int32` (4B per posting, 6x smaller, zero GC scan); raised `maxPostings` to `32 << 20`; reused `cache.clean` during unrefreshed `Pending`/`Stale` writes when `refreshGen`, `MappingVersion`, and `writes` match (eliminating full postings rebuilds on every write in `mixed_rw`).
  - `servers/go/internal/search/postings.go`: added `textMatchCandidates` (with AND intersection / OR union), `multiMatchCandidates`, and generalized `boolCandidates` to handle `keyword`, `match`, `multi_match`, `match_phrase`, `range`, and `geo_distance`/`geo_bounding_box` clauses (intersecting required posting lists while preserving full validation/error visibility).
- **Verification**:
  - `cd servers/go && go test -race ./...` — PASS
  - `pytest` (1,635 tests across `test_30_search`, `test_31_fulltext`, `test_32_queries`, `test_33_search_api`, `test_34_parity_errors`, `test_38_parity_ingest_geo`, `test_63_refresh_visibility`, `test_90_negative`) — 1,635 passed in 2.49s, 0 regressions.
  - Benchmark results: `bench/results/20261213-142201` (full Go vs Rust) and `bench/results/20261213-143418` (Go `index,search,mixed` after pending-cache reuse fix).
- **Outcome**: **KEPT**. Massive latency wins across 10+ search workloads (`agg_terms` 70,500x, `bool` 1,747x, `geo_distance` 195x, `match_and` 113x, `multi_match` 70x, `match` 57x, `highlight` 66x, `sort_date` 54x) and **-568 to -710 MiB** lower peak RAM.

---

## Next Bottlenecks (Prioritized Backlog)

1. **Eliminate per-doc re-tokenization in `evalMatch` + `termStatsFor` bloat (`search_match`, `search_match_frequent`, `search_match_and`, `search_sort_date`, `search_highlight`, `search_deep_from`, `mixed_rw`)**:
   - Currently `evalMatch` still calls `AnalyzeDocField(field, s)` twice per candidate doc AND `bm25FieldScore` builds `termStatsFor` (`map[string][]string` for all 100k docs, ~1+ GB RAM) on the first text query and re-builds `tf := map[string]int{}` per doc.
   - Storing compact term frequencies (TF) + doc lengths (`[]uint32`) alongside postings (or fast postings-backed BM25 scoring directly in `evalMatch` / `search`) will drop `search_match` from ~200 ms -> ~0.5 ms, `search_match_frequent` from ~6,400 ms -> ~3 ms, `search_deep_from` from ~7,600 ms -> ~15 ms, and free ~1 GB of `termStatsCache` RAM!
2. **`search_agg_metrics` (465 ms vs Rust 0.18 ms — 2,587x slower)**:
   - Profile `search_agg_metrics` (`range` query on `quantity` + `avg(price)`, `max(rating)`, `sum(quantity)`): likely allocating `[]model.Posting` + sorting in `QueryRange` + per-doc map lookup in metric aggs instead of streaming over numeric doc-value columns.
3. **`search_filter_term_range` (13.85 ms vs Rust 0.93 ms), `search_sort_price` (16.4 ms vs Rust 2.58 ms), `search_search_after` (22.3 ms vs Rust 3.19 ms)**:
   - Profile per-doc evaluation overhead (`NewQueryCtxForDoc`, map allocations in `evalTerm`/`evalRange`, sort column lookups, and `size=0` vs top-K collection).
4. **Compact `_source` / `DocValues` RAM & startup/first-query latency**:
   - After eliminating `termStatsCache`, check remaining RAM gap vs Rust and `first_query_ms` after restart (currently 7.5s vs Rust 5.7ms due to lazy postings build on first query).
