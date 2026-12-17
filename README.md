<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/logo/logo-dark.svg">
    <img src="docs/logo/logo-light.svg" alt="SlopenSearch" width="480">
  </picture>
</p>

<p align="center"><b>An experimental, OpenSearch-compatible search server.</b><br>
The goal: same REST API, same responses, same errors — faster and leaner, in a single small binary.</p>

---

> [!NOTE]
> SlopenSearch is under active development and not production-ready yet: part of the API
> is still missing (see [Status](#status)), and access control currently covers a limited
> set of permissions. See the [single-node deployment guide](docs/single-node.md) for
> HTTPS, authentication and recovery. Planned work is listed in [ROADMAP.md](ROADMAP.md).

SlopenSearch aims to speak the OpenSearch 3.9 REST API closely enough that an existing
client does not notice the difference. There are two independent implementations, one in
**Go** and one in **Rust**, and both are measured against the same black-box test suite.

Two things are measured, and both matter:

- **Compatibility.** The suite *is* the specification. It includes about 7,200 REST tests verified
  against a real OpenSearch 3.9.0, pinning down status codes, error types, response shapes
  and quirks.
- **Performance.** Standard [opensearch-benchmark](https://github.com/opensearch-project/opensearch-benchmark)
  workloads run against the reference OpenSearch and both servers in containers with the
  same CPU and memory limits. Throughput, latency and memory relative to the reference
  are the scoreboard; passing the suite is the baseline, being faster than OpenSearch is
  the goal (see [Performance](#performance)).

## Status

Local run on 2026-12-17 (Go and Rust on `main`).

| Test suite | Go | Rust |
|---|---:|---:|
| Single-node REST, sequential | 7,201 passed | 7,201 passed |
| Single-node REST, four parallel workers | 7,201 passed | 7,201 passed |
| Crash recovery with `SIGKILL` (`test_95`) | 31 passed | 31 passed |
| Multi-node cluster & shard routing (`test_96`) | 148 passed | 148 passed |
| Cross-DC & Cross-Cluster Search (`test_97`) | 147 passed | 147 passed |
| Server configuration, including storage failures and scoped authorization (`test_98`) | 9 passed | 9 passed |

Use `make go-score` or `make rust-score` for results by area.
Both servers store their state on disk by default (`SLOP_DATA_DIR`, default `./data`; in Docker a named volume per server) and survive restarts and crashes; `SLOP_IN_MEMORY=true` keeps everything in memory instead (see [servers/go/README.md](servers/go/README.md#persistence) and [servers/rust/README.md](servers/rust/README.md)).

## Performance

Standard benchmark results are recorded in [`bench/history.jsonl`](bench/history.jsonl)
as ratios against the OpenSearch reference (`> 1` means better than OpenSearch).

### Go and Rust native benchmark, 2026-12-17

Recent optimizations across both implementations:

- **Full-text & multi-field search**: direct BM25 posting scorers for `match` and `multi_match`, direct constant-score filter & numeric `term` execution, and skip-aware `deep_from` top-K selection.
- **k-NN vector search**: compact contiguous `f32` vector storage with parallel 4×-unrolled exact scan (`recall@10 = 1.000` on 20k × 128d) and indexed numeric pre-filtering (`knn_filter`).
- **Geo, scripting & scroll**: 2D `GeoBox` lat/lon intersection in Rust, parallel columnar float64 VM for Painless/expressions/`field_value_factor`/geo decay in Go, and zero-clone raw JSON scroll streaming.
- **Writes & durability**: off-lock parallel `DocValues` bulk preparation in Go (`+43%` text bulk, `+50%` vector bulk), group-committed WAL `fdatasync` outside the store write lock in Rust (`update_single` 11.8× faster, `delete_single` 5.4× faster), and index-backed `delete_by_query`.

Native run (`bench/run.py --size small`, 100,000 text docs + 20,000 × 128d vectors, 4 search clients / 8 write clients, durable on-disk WAL, `recall@10 = 1.000` and 10/10 totals & aggs parity):

| Workload | Go (ops/s) | Go p50 / p99 (ms) | Rust (ops/s) | Rust p50 / p99 (ms) |
|---|---:|---:|---:|---:|
| `index_text` (100k docs) | 27,183 docs/s | 186.5 / 1,528.5 | 26,101 docs/s | 261.3 / 695.4 |
| `index_vectors` (20k × 128d) | 28,595 docs/s | 97.8 / 212.7 | 29,984 docs/s | 124.5 / 163.9 |
| `match` | 12,550.0 | 0.29 / 0.74 | 7,363.8 | 0.49 / 1.15 |
| `match_frequent` | 8,127.0 | 0.45 / 1.14 | 1,242.5 | 3.03 / 6.51 |
| `match_and` | 9,181.2 | 0.41 / 0.89 | 5,373.8 | 0.68 / 1.53 |
| `multi_match` | 6,325.1 | 0.55 / 1.78 | 4,423.1 | 0.77 / 2.39 |
| `bool` | 3,937.1 | 0.82 / 3.94 | 1,257.1 | 2.97 / 5.31 |
| `filter_term_range` | 10,115.2 | 0.37 / 0.75 | 3,126.6 | 1.05 / 3.78 |
| `geo_distance` | 7,972.4 | 0.45 / 1.14 | 4,119.6 | 0.91 / 1.84 |
| `sort_price` | 2,177.5 | 1.53 / 5.62 | 1,354.5 | 2.60 / 6.17 |
| `sort_date` | 6,820.2 | 0.53 / 1.27 | 4,255.2 | 0.84 / 2.09 |
| `agg_terms` | 23,761.2 | 0.15 / 0.35 | 19,633.0 | 0.19 / 0.41 |
| `agg_date_histogram` | 12,736.2 | 0.18 / 0.45 | 6,722.0 | 0.50 / 1.40 |
| `agg_metrics` | 22,492.2 | 0.16 / 0.41 | 14,059.9 | 0.19 / 0.51 |
| `highlight` | 4,878.6 | 0.72 / 1.84 | 2,224.0 | 1.52 / 5.85 |
| `deep_from` (`from=5000`) | 959.5 | 3.76 / 9.49 | 705.8 | 5.42 / 11.06 |
| `search_after` | 1,643.6 | 1.70 / 3.26 | 937.8 | 3.24 / 7.90 |
| `knn` (`recall@10 = 1.000`) | 1,859.9 | 2.06 / 3.63 | 2,754.3 | 1.38 / 2.33 |
| `knn_filter` (`recall@10 = 1.000`) | 2,977.3 | 1.27 / 2.45 | 4,660.9 | 0.77 / 1.66 |
| `update_single` | 1,949.0 | 4.00 / 5.42 | 744.4 | 4.69 / 12.82 |
| `delete_single` | 1,962.5 | 4.01 / 5.55 | 1,599.5 | 4.93 / 9.69 |
| `bulk_update` | 23,805 docs/s | 309.6 / 398.9 | 12,233 docs/s | 519.5 / 1,243.9 |
| `delete_by_query` | 33.7 | 7.69 / 122.7 | 39.4 | 17.94 / 57.14 |
| `first_query_after_restart` | — | 1.3 ms | — | 8.4 ms |
| Idle memory after index / restart | — | 705 / 1,595 MiB | — | 1,586 / 2,042 MiB |

### Rust and Go bulk indexing, 2026-12-12

Rust borrows scalar field mappings and source values during indexing and moves
bulk items into the response. Go parses the request before acquiring the store
lock and passes each decoded document to ingest directly.

Native benchmarks used 120,000 `geonames` documents, eight clients, 5,000
documents per request, and four pinned server CPUs. Each run used a fresh data
directory and durable writes. The table shows medians across four alternating
runs per build.

| Server | Bulk p50 before → after | Bulk p95 before → after | Documents/s before → after |
|---|---:|---:|---:|
| Rust | 2,624 → 2,182 ms | 3,137 → 2,696 ms | 14,452 → 17,229 |
| Go | 1,917 → 1,613 ms | 2,733 → 1,903 ms | 20,868 → 24,439 |

Median peak server RSS was 1.84 → 1.79 GiB for Rust and 0.90 → 0.97 GiB for Go.

### Rust first script score, 2026-12-12

Painless builds typed columns directly from doc values. Large columns are
built in two parts in parallel and joined in document order.

Each build answered four first requests per operation on fresh in-memory
indexes with 120,000 `geonames` documents and four pinned server CPUs. The
median time includes building the relevant column. The responses matched after
removing `took`.

| Operation | First request before | First request after |
|---|---:|---:|
| `field_value_script_score` | 181.3 ms | 90.6 ms |
| `decay_geo_gauss_script_score` | 214.3 ms | 108.7 ms |

Median peak server RSS was 1.64 GiB for both builds. With 140 alternating
warm requests per build for each operation, the median changed from 16.22 to
15.80 ms for field-value scoring and from 23.96 to 24.53 ms for geo scoring.

### Rust script scoring, 2026-12-12

Rust prepares `script_score` options once per index query plan and runs single
expressions directly in the compiled Painless executor. Painless also reads
indexed field values without copying them first.

OpenSearch Benchmark ran both Rust builds on 120,000 `geonames` documents with
4 CPUs and 8 GiB of memory per container. Search tasks used one client, five
warmup iterations and 20 measured iterations. Times are median service times.

| Operation | Before | After | Reduction |
|---|---:|---:|---:|
| `field_value_script_score` | 11.13 ms | 8.46 ms | 24.0% |
| `decay_geo_gauss_script_score` | 14.88 ms | 11.71 ms | 21.3% |

An alternating run with in-memory containers on the same four pinned CPUs
measured reductions of 29.3% and 24.1%, respectively, over 40 requests per build
for each query. Responses matched after removing `took`, and peak server RSS was
about 1.59 GiB for both builds. See the [first-request comparison](#rust-first-script-score-2026-12-12)
for column construction timings.

### Rust terms aggregation, 2026-12-12

For a `terms` aggregation with the default order and no `include` or `exclude`
filter, Rust selects the buckets needed for the response and sorts that subset.
The response keeps the same bucket order and `sum_other_doc_count`.

Two container comparisons against `a6f061b` used 120,000 `geonames` documents,
4 CPUs and an 8 GiB memory limit per server. The benchmarks measured
`numeric-term-cardinality-agg-high`, a `terms` aggregation requesting 50,000 buckets.

| Measurement | Before | After | Reduction |
|---|---:|---:|---:|
| OpenSearch Benchmark median service time (5 warmup, 20 measured iterations) | 189.5 ms | 141.4 ms | 25.4% |
| Alternating requests to both Rust builds on the same pinned CPUs (20 per build) | 200.6 ms | 153.9 ms | 23.3% |

In the alternating run, server CPU time per request fell from 220 ms to 175 ms,
peak RSS was about 1.66 GiB for both builds, and the aggregation responses matched
after removing `took`.

### Go search, 2026-12-12

Go normalizes large inline keyword `terms` lists once per search request and
looks up each document's values in the resulting set. The benchmark supplies
45,587 terms per request. Go also keeps document positions for `_doc` sorting,
precomputes field sort keys, and reuses phrase analysis, score script setup,
and aggregation field metadata. Field-only `terms` aggregations on root keyword
and integer fields can read just the requested field, and buckets without
sub-aggregations skip retaining documents.

The before and after runs indexed 120,000 `geonames` documents with the same
four pinned CPUs, 24 GiB container limit, and 220-second per-task deadline.
Times are median service times. The scroll operation fetches 25 pages of 1,000 hits.

| Operation | Before (ms) | After (ms) |
|---|---:|---:|
| `large_terms` | timeout | 249 |
| `large_filtered_terms` | timeout | 355 |
| `large_prohibited_terms` | 20,413 | 268 |
| `scroll` | 46,287 | 518 |
| `phrase` | 1,033 | 512 |
| `desc_sort_geonameid` | 788 | 214 |
| `country_agg_uncached` | 1,489 | 1,062 |
| `numeric-term-cardinality-agg-high` | 1,355 | 342 |
| `expression` | 793 | 344 |
| `painless_dynamic` | 1,040 | 727 |
| `field_value_script_score` | 869 | 357 |

The full follow-up run completed both previously timed-out `terms` operations.
`expression` reached the watchdog deadline in that run and completed with zero
errors on an isolated repeat. The table uses its repeat measurement.

In a native control, both builds returned identical aggregation results on
120,000 documents. Over five alternating requests per build per operation, the
median fell from 1,142 to 261 ms for the high-cardinality aggregation and from
1,412 to 1,161 ms for the uncached country aggregation.

### Go Painless execution, 2026-12-12

Painless prepares its context variable layout and return position at compile
time. The interpreter allocates local variable maps on demand, and the document
lookup holds the first two fields without a per-document hash table.

Native runs alternated six requests per build on the same four pinned CPUs
with 120,000 `geonames` documents. Responses matched after removing `took`.

| Operation | p50 before → after |
|---|---:|
| `painless_dynamic` | 777 → 555 ms |
| `painless_static` | 653 → 620 ms |
| `field_value_script_score` | 458 → 341 ms |
| `decay_geo_gauss_script_score` | 590 → 710 ms |

In a separate paired run, preparing geographic decay parameters reduced
`decay_geo_gauss_function_score` from 317 to 271 ms. The script variant
measured 520 and 516 ms in that run. Both variants returned matching responses.

### Go terms with numeric metrics, 2026-12-12

For a keyword `terms` aggregation with numeric `sum`, `min`, `max` or `avg`
sub-aggregations, Go reads the requested fields from the matched hits and
updates each bucket during collection. Repeated fielddata values share their
analyzer results within the request. In a paired warm run on 120,000 documents,
one `terms` aggregation with all four metrics and buckets ordered by `max`
went from 1,172.41 to 178.03 ms with identical results after removing `took`.

Dense keyword aggregations with numeric metrics can reuse per-view bucket
ordinals for single-valued rows. On 1,000,000 documents, median
`country_agg_uncached` went from 1,886 to 1,434 ms in paired warm requests.

The `country_agg_uncached` reruns used four pinned CPUs and 24 GiB per
container at both sizes. Each run used two warmups and either ten measured
requests at 120,000 documents or five at 1,000,000. Peak memory is the sampled
container working set during the query task. The before and after responses
matched at both sizes after removing `took`.

| Documents | p50 service time before → after | Peak memory before → after |
|---|---:|---:|
| 120,000 | 1,148 → 191 ms | 1.54 → 1.20 GiB |
| 1,000,000 | 10,485 → 2,085 ms | 13.83 → 8.73 GiB |

```bash
make bench-geonames TARGETS=go ARGS='--include-tasks country_agg_uncached --cpuset-cpus 4-7'
make bench-geonames TARGETS=go \
  ARGS='--include-tasks country_agg_uncached --cpuset-cpus 4-7 --params ingest_percentage=8.7 --params iterations=5'
```

### Go keyword postings, 2026-12-12

Exact keyword `term` and inline `terms` queries can use per-field postings to
find candidates in document order. The first eligible request builds the
postings for its search view.

In six alternating warm requests per build on 120,000 `geonames` documents,
`term` fell from 207.33 to 0.61 ms and `large_terms` fell from 307.80 to
100.84 ms. Both builds used the same four pinned CPUs, and their responses
matched after removing `took`.

The same paired setup measured `phrase` at 538.95 ms before text postings and
0.40 ms with postings. Candidate selection uses a required token, then checks
phrase positions and computes the score for each candidate. Shard scoring
also reuses token postings for document frequencies.

For queries with matching documents, another paired run on 120,000 documents
measured `term` on the `AD` country code at 205.45 and 8.37 ms and `phrase`
on `Pic de Font Blanca` at 958.51 and 51.50 ms. Both queries sorted by
`geonameid`. These medians compare `348cc67` and `13eee6c` over six alternating
warm requests per build. The responses matched after removing `took`.

In separate persistent Docker runs on 1,000,000 documents with four CPUs and
a 24 GiB limit, warm `term` went from 2,176.23 to 0.79 ms. Peak sampled
container working set during query tasks went from 8.58 to 7.05 GiB. Median
bulk throughput was 14,651 and 13,619 documents/s, respectively. Each build was
run once, and the first eligible search builds the postings after indexing.

After a small batch of writes, the next refreshed search can update affected
postings from the previous values. In six paired runs on 1,000,000 documents,
the first `term` after a bulk request with 34 mixed operations and a refresh
went from 1,281 to 53.93 ms, with matching responses.

On 1,000,000 documents and five shards, Go now reuses live-document counts
from the current search view and counts matching term postings by shard.
In 20 alternating warm requests per build on four pinned CPUs, the scored
`Pic de Font Blanca` phrase went from 627 to 8.12 ms (p50) and from 662 to
9.64 ms (p95). With `dfs_query_then_fetch`, p95 went from 148 to 4.93 ms.
Both modes returned the same hit and score across builds. The single cold
`query_then_fetch` sample was 3.57 s before and 4.86 s after.

For eligible keyword clauses in a `bool` query, Go uses the smallest postings
list from `must` or `filter` to select candidates. In a paired run with six
alternating warm requests per build on 1,000,000 documents, median
`large_filtered_terms` went from 2,432 to 210 ms with matching responses.

For dense lists, Go combines postings with a bitmap and emits results in
document order. In a synthetic union over 1,000,000 document ordinals,
allocated bytes fell from 60.2 MB to 6.9 MB per union. In a separate paired
Geonames run at the same size, median `large_terms` went from 206 to 200 ms.

### Go field sorting and aggregation-only searches, 2026-12-12

In paired warm runs on 120,000 documents, bounded stable sorting reduced
`desc_sort_geonameid` from 228.74 to 159.56 ms. The same run measured
`asc_sort_with_after_population` at 161.00 and 169.36 ms. With direct
collection for `size: 0`, `country_agg_uncached` went from 216.33 to 193.89 ms
and `numeric-term-cardinality-agg-high` from 320.66 to 296.68 ms. The compared
responses matched after removing `took`.

For a simple `match_all` on one index, Go counts the refreshed documents and
collects only the requested page. A paired warm run on 120,000 documents
measured 67.80 to 0.66 ms for the first page and 65.60 to 1.73 ms with
`from: 9000` and exact total tracking. Responses matched after removing `took`.

Single-valued numeric and date sort keys can be read from a column for the
current view. A paired warm run on 120,000 documents measured 161.89 to
67.90 ms for `desc_sort_geonameid` and 157.65 to 63.41 ms for
`asc_sort_with_after_population` with matching responses.

Eligible score-sorted searches retain a bounded prefix and count every match.
In a paired warm run at 120,000 documents, a common `term` with
`from: 100` took 87.14 and 77.42 ms. The same builds took 315.11 and 325.54 ms
for `field_value_script_score`. Both compared responses matched.

Go now prepares field-value scoring options once per request and reads a
numeric column for dense `field_value_factor` searches. Numeric expressions
avoid temporary slices for single-value reads and small math calls. In a
paired warm run on 120,000 documents, `field_value_function_score` went from
177.22 to 93.69 ms and `expression` went from 353.71 to 344.90 ms.

For a read-only Painless scoring expression with supported math calls, Go
prepares the operands once and reuses the immutable parameters. On 120,000
documents, `painless_dynamic` went from 596.29 to 411.98 ms and
`field_value_script_score` went from 292.27 to 215.04 ms in paired warm runs.

### Rust scroll, 2026-12-13

Eligible single-index `match_all` scrolls read the saved view in document
order. In paired runs on 120,000 documents, 25 pages of 1,000 hits took 292
and 225 ms respectively. With `_source` disabled the same runs took 87.31
and 56.96 ms. All compared pages matched after removing `took` and the
scroll ID.

Eligible Rust field sorts now retain a bounded page when fetching stored or
mapped fields, and merge bounded pages across indices with the same sort
types. In paired warm runs with 120,000 documents per index, the median
went from 128.86 to 5.31 ms for one index with fetched fields and from
596.43 to 6.96 ms for two indices with `search_after`. Both responses
matched their baseline apart from `took`.

### Cardinality, 2026-12-13

Rust and Go stream `cardinality` values into a sparse HyperLogLog++ sketch.
The sketch switches to byte registers as it fills. Dense sketches use 16 KiB
of register storage by default and at most 256 KiB per aggregation bucket.
Integer, floating-point and keyword estimates matched OpenSearch 3.9 at eight
precision thresholds on the same fixture with one and five shards.

### Rust source memory, 2026-12-13

Rust stores one parsed copy of `_source` for bulk writes and serializes it
when a document read needs the original byte representation. Single-document
writes retain input bytes when they differ from serialization. On one
million GeoNames documents in memory, steady RSS after refresh went from
13.12 to 12.66 GiB (467 MiB lower). Median bulk time went from 285.74 to
265.20 ms per 5,000 documents. Median `GET _source` stayed at 0.084 ms.

### Exact kNN, 2026-12-13

Rust ranks root kNN queries once per searched index and uses a bounded heap.
Go reuses prepared rankings for the request. Both reuse a vector buffer and
use postings for eligible filters. Median latencies below are paired runs
on the same synthetic 16-dimensional vectors with `k=10`.

| Engine | Documents | Unfiltered before → after | Filtered before → after |
|---|---:|---:|---:|
| Rust | 4,500 | 302.55 → 6.05 ms | 224.05 → 1.09 ms |
| Go | 50,000 | 115.49 → 43.61 ms | 96.54 → 24.36 ms |

### Native Rust comparison, 2026-12-11

Local release builds were compared against `f2b11e8` on 460,000 documents from
the `geonames` corpus, with four CPUs assigned to the server. The table shows median
times after warmup. Search and aggregation results matched between builds.

| Operation | Before | After |
|---|---:|---:|
| Bulk append, 5,000 documents per request | 592 ms | 347 ms |
| `field_value_function_score` | 141 ms | 7.6 ms |
| `decay_geo_gauss_function_score` | 213 ms | 14.8 ms |
| `numeric-term-cardinality-agg-high` | 2,363 ms | 593 ms |
| `scroll`, 25 pages of 1,000 hits | 1,214 ms | 548 ms |

The first scoring request builds the relevant columns. On this corpus, the first
`field_value_function_score` request took 146 ms before and 296 ms after. A separate
`country_agg_uncached` repeat measured 69 ms before and 72 ms after.

On 115,000 documents, the median time for a repeated ID lookup in an open PIT after
a live document update fell from 243 ms to 0.63 ms. Two 10-minute mixed-load runs with
concurrent writes, searches and PITs completed 1,525 and 3,067 bulk requests respectively.
Peak server RSS fell from 14.5 GiB to 2.4 GiB. Recovery after a crash on 230,000 documents
took 16.2 seconds before and 9.8 seconds after.

### Container comparison, 2026-12-12

To repeat the Go performance checks, use the two Geonames regression profiles.
The first runs the full 120,000-document sample schedule. The second checks
selected search tasks on 1,000,000 documents. Both verify the indexed document
count, record bulk throughput and container RAM, and report p50, p95 and a
normalized response digest for the fixed queries.

```bash
make bench-geonames-regression TARGETS=go \
  ARGS='--cpuset-cpus 4-7 --out bench/results/go-baseline'
make bench-geonames-regression TARGETS=go \
  ARGS='--cpuset-cpus 4-7 --out bench/results/go-candidate --baseline bench/results/go-baseline'
make bench-scorecard DIR=bench/results/go-candidate/120k
make bench-scorecard DIR=bench/results/go-candidate/1m
```

Use `TARGETS=ref,go,rust` to measure all three engines. See the benchmark guide
for report fields and sampling details. [Benchmark guide](bench/README.md)

OpenSearch 3.9.0, Rust, and Go ran the same OpenSearch Benchmark `geonames`
`sample` workload with 120,000 indexed documents. Each container used the same
four pinned CPUs and a 24 GiB memory limit. OpenSearch used a 12 GiB JVM heap.
Indexing used eight clients. Search tasks used one client with two warmup and
ten measured iterations. Scroll used one warmup and three measured iterations.
The three large-terms tasks used one warmup and two measured iterations. The
per-task time limit was 220 seconds. The Go rerun used server commit `32b7b0b`
and 100 measured iterations each for `term` and `phrase`. The OpenSearch and
Rust columns use the earlier runs at the same corpus size and container limits.

The table shows median service time in milliseconds. `Rust vs Go` divides Go's
median by Rust's, so values above 1× favor Rust. The OpenSearch ratios use the
same convention. Ratios are shown for operations that completed without errors.
Earlier runs are in the [benchmark history](bench/history.jsonl).
The standard `term` and `phrase` requests returned zero hits on the sampled
Go indexes. The fixed regression queries measure searches with matching hits.

| Operation | OpenSearch 3.9.0 | Rust | Go | Rust vs OpenSearch | Go vs OpenSearch | Rust vs Go |
|---|---:|---:|---:|---:|---:|---:|
| `index-append` | 2,825 | 2,044 | 1,748 | **1.38×** | **1.62×** | 0.86× |
| `index-stats` | 10.73 | 2.08 | 0.97 | **5.16×** | **11.01×** | 0.47× |
| `node-stats` | 13.06 | 3.33 | 2.19 | **3.92×** | **5.98×** | 0.66× |
| `match-all` | 21.56 | 0.82 | 46.12 | **26.22×** | 0.47× | **56.09×** |
| `term` | 13.42 | 0.67 | 0.46 | **20.01×** | **29.42×** | 0.68× |
| `phrase` | 28.29 | 1.08 | 0.66 | **26.21×** | **42.57×** | 0.62× |
| `country_agg_uncached` | 11.82 | 34.01 | 172 | 0.35× | 0.07× | **5.07×** |
| `country_agg_cached` | 5.64 | 2.35 | 0.35 | **2.41×** | **16.04×** | 0.15× |
| `scroll` | 281 | 2,015 | 386 | 0.14× | 0.73× | 0.19× |
| `expression` | 10.48 | 22.79 | 343 | 0.46× | 0.03× | **15.06×** |
| `painless_static` | 12.19 | 32.89 | 571 | 0.37× | 0.02× | **17.37×** |
| `painless_dynamic` | 9.28 | 35.53 | 552 | 0.26× | 0.02× | **15.55×** |
| `decay_geo_gauss_function_score` | 11.95 | 15.90 | 269 | 0.75× | 0.04× | **16.89×** |
| `decay_geo_gauss_script_score` | 10.81 | 37.06 | 565 | 0.29× | 0.02× | **15.26×** |
| `field_value_function_score` | 6.61 | 3.27 | 168 | **2.02×** | 0.04× | **51.46×** |
| `field_value_script_score` | 9.30 | 8.31 | 340 | **1.12×** | 0.03× | **40.85×** |
| `large_terms` | 95.36 | 39.61 | 93.91 | **2.41×** | **1.02×** | **2.37×** |
| `large_filtered_terms` | 69.01 | 41.26 | 316 | **1.67×** | 0.22× | **7.66×** |
| `large_prohibited_terms` | 57.92 | 38.80 | 278 | **1.49×** | 0.21× | **7.15×** |
| `desc_sort_population` | 7.92 | 7.03 | 137 | **1.13×** | 0.06× | **19.46×** |
| `asc_sort_population` | 4.37 | 6.20 | 129 | 0.71× | 0.03× | **20.78×** |
| `asc_sort_with_after_population` | 4.88 | 5.75 | 150 | 0.85× | 0.03× | **26.14×** |
| `desc_sort_geonameid` | 8.18 | 7.37 | 140 | **1.11×** | 0.06× | **18.97×** |
| `desc_sort_with_after_geonameid` | 8.44 | 8.33 | 232 | **1.01×** | 0.04× | **27.90×** |
| `asc_sort_geonameid` | 7.21 | 6.77 | 139 | **1.06×** | 0.05× | **20.54×** |
| `asc_sort_with_after_geonameid` | 6.09 | 6.68 | 183 | 0.91× | 0.03× | **27.34×** |
| `numeric-term-cardinality-agg-high` | 112 | 190 | 285 | 0.59× | 0.39× | **1.50×** |

Measured indexing throughput was 8,274 docs/s for OpenSearch, 32,998 for Rust,
and 12,883 for Go.

**Container memory**

Memory is in GiB. The sampler reads cgroup v2 usage minus inactive file cache
at 250 ms intervals, using the same metric as `docker stats`. Peaks are the
highest samples in each phase. The memory ratio divides Go usage by Rust usage,
so values below 1× favor Go.

| Phase | OpenSearch (GiB) | Rust (GiB) | Go (GiB) | Rust vs Go |
|---|---:|---:|---:|---:|
| Bulk indexing peak | 12.71 | 1.65 | 1.02 | 0.62× |
| At the end of index setup | 12.71 | 1.62 | 1.02 | 0.63× |
| Scroll peak | 12.75 | 1.63 | 1.26 | 0.77× |
| High-cardinality `terms` peak | 12.78 | 1.81 | 1.31 | 0.73× |
| Peak across the benchmark | 12.78 | 1.81 | 1.31 | 0.73× |

**Go regression across corpus sizes**

The Go profiles verified exact document counts and completed with zero task
errors or OOM kills. The large-terms columns report OSB median service time.

| Documents | Bulk docs/s | Bulk peak (GiB) | Query peak (GiB) | `large_terms` p50 (ms) | `large_filtered_terms` p50 (ms) |
|---:|---:|---:|---:|---:|---:|
| 120,000 | 12,883 | 1.02 | 1.31 | 94 | 316 |
| 1,000,000 | 15,605 | 7.82 | 9.43 | 213 | 2,257 |

The fixed queries returned hits or buckets and produced identical digests
across 20 measured requests per corpus size. The table shows client time.

| Fixed query | 120,000 p50 / p95 (ms) | 1,000,000 p50 / p95 (ms) |
|---|---:|---:|
| `term` | 12.37 / 13.09 | 6.04 / 7.26 |
| `phrase` | 46.95 / 57.40 | 579 / 681 |
| `country_metrics` | 174 / 193 | 1,899 / 2,172 |
| `field_script` | 223 / 264 | 2,151 / 2,640 |

**OpenSearch JVM heap**

OpenSearch also ran with a 4 GiB heap under the same 24 GiB container limit.
These are single runs per heap size.

| Measurement | 4 GiB heap | 12 GiB heap |
|---|---:|---:|
| Indexing throughput (docs/s) | 36,135 | 8,274 |
| Bulk indexing p50 (ms) | 1,029 | 2,825 |
| `term` p50 (ms) | 4.57 | 13.42 |
| `scroll` p50 (ms) | 276 | 281 |
| `field_value_script_score` p50 (ms) | 5.89 | 9.30 |
| High-cardinality `terms` p50 (ms) | 113 | 112 |
| Peak container memory (GiB) | 4.61 | 12.78 |

Both runs recorded zero old-generation collections in the JVM samples. The
sampled heap use reached 49% at 4 GiB and 18% at 12 GiB, leaving headroom at
both sizes for this workload. Two memory-only repeats at 120,000 documents
with a 12 GiB heap measured 20,651 and 29,633 docs/s during bulk indexing,
showing substantial run-to-run throughput variation.

**Memory at one million documents**

The memory-only runs used fresh indexes at each size and verified document
counts through the stats API. They used eight bulk clients, four pinned CPUs,
and a 24 GiB limit per container. OpenSearch used a 12 GiB JVM heap in both runs.
Idle memory is the median over the final 15 seconds of a 30-second idle period
following index setup.

| Engine | Bulk peak at 120k (GiB) | Idle at 120k (GiB) | Bulk peak at 1M (GiB) | Idle at 1M (GiB) |
|---|---:|---:|---:|---:|
| OpenSearch | 12.70 | 12.71 | 12.74 | 12.75 |
| Rust | 1.65 | 1.64 | 13.03 | 13.03 |
| Go | 1.03 | 1.03 | 7.48 | 7.48 |

All three reported zero container out-of-memory kills. The highest raw cgroup
peak was 13.77 GiB in Rust. At the end of the million-document run, OpenSearch
reported 18% JVM heap usage and zero old-generation collections.

**Run these benchmarks**

Use four available host CPUs for `--cpuset-cpus`, or omit the flag to let Docker
schedule them. Keep the CPU set and container memory limit the same for each
run you compare.

```bash
make bench-osb-setup
make bench-geonames TARGETS=ref,rust,go ARGS='--cpuset-cpus 4-7 --out bench/results/geonames-12g'
make bench-geonames TARGETS=ref ARGS='--cpuset-cpus 4-7 --heap 4g --out bench/results/geonames-4g'

make bench-geonames-memory TARGETS=ref,rust,go GEONAMES_DOCS=120000 \
  ARGS='--cpuset-cpus 4-7 --out bench/results/geonames-memory-120k'
make bench-geonames-memory TARGETS=ref,rust,go GEONAMES_DOCS=1000000 \
  ARGS='--cpuset-cpus 4-7 --out bench/results/geonames-memory-1m'

make bench-scorecard DIR=bench/results/geonames-12g
make bench-scorecard DIR=bench/results/geonames-memory-120k
make bench-scorecard DIR=bench/results/geonames-memory-1m
```

`bench-geonames-memory` verifies the indexed document count through the stats API,
then samples idle memory for 30 seconds. The scorecard shows the bulk peak and
the median and peak over the last 15 seconds at idle. Each output directory keeps
the raw per-engine JSON. To compare JVM heaps, use `tasks.*.osb.service_time`,
`resources_total.mem_peak`, and `jvm.gc.collectors` in `osb-geonames-ref.json`
from the two runs.

How the benchmarks work, the scorecard format and profiling: [bench/README.md](bench/README.md).
How the engine executes queries from the index: [docs/engine-design.md](docs/engine-design.md).
Working on speed: [CONTRIBUTING.md](CONTRIBUTING.md#making-it-faster-performance-work).

## Quick start

Only Docker is needed.

```bash
make go-up                 # Go server on http://localhost:9291
curl localhost:9291
make go-test               # run the whole suite against it
make down                  # stop everything
```

Same for Rust (`make rust-up`, `:9292`) and for the reference OpenSearch
(`make ref-up`, `:9290`). `make help` lists all targets.

## Working on one implementation

The Go and Rust servers share nothing but the test suite. A Go developer never needs a
Rust toolchain and vice versa — the build happens inside Docker.

| | Go | Rust |
|---|---|---|
| Code | [`servers/go`](servers/go/README.md) | [`servers/rust`](servers/rust/README.md) |
| Run the suite | `make go-test` | `make rust-test` |
| One area | `make go-test ARGS="-m aggs"` | `make rust-test ARGS="-m aggs"` |
| One file | `make go-test ARGS=tests/test_41_aggs_bucket.py` | `make rust-test ARGS=tests/test_41_aggs_bucket.py` |
| Matching tests | `make go-test ARGS="-k terms_order"` | `make rust-test ARGS="-k terms_order"` |
| Pass rate per file | `make go-score` | `make rust-score` |
| Native, no Docker | `make go-dev` | `make rust-dev` |

`*-test` rebuilds the image, restarts the server and runs pytest in a container, so
every run sees your latest code. Test files run in 4 parallel workers; set `JOBS=0` to
run sequentially. Failures are reported one line each; add `TB=long` for full
tracebacks when debugging a few tests (`make go-test TB=long ARGS="-k terms_order"`). Reports from `*-score` are
kept in `.score/<server>/`.

[CI](.github/workflows/ci.yml) builds both binaries, runs their unit tests and checks
the single-node REST suite sequentially and in parallel. Crash-recovery tests run
separately against on-disk stores and restart each server using `SIGKILL`. CI also
checks HTTPS, Basic Auth, the memory breaker, journal write failures and restoration
from an offline copy.

The loop: pick a red area, read what the tests expect and what the real OpenSearch
answered (`make ref-show T=<test name>`), make it green, check nothing else broke.
You don't need to run OpenSearch for this — see [Reference answers](#reference-answers).

## The test suite

Each file has a pytest marker, so an area can be run on its own (`ARGS="-m <marker>"`):

| Marker | File | What it covers |
|---|---|---|
| `cluster` | `test_01_cluster.py` | root, health, state, settings, nodes, tasks, `_cat/*` |
| `admin` | `test_11_index_admin.py` | index lifecycle, settings, aliases, templates, rollover, data streams, reindex |
| `documents` | `test_21_documents.py` | CRUD, versioning, routing, `_mget`, `_update`, `_bulk`, by-query APIs |
| `documents` | `test_23_nonstandard_json.py` | `NaN`/`Infinity` tokens in `_bulk`, `_update` and ingest bodies |
| `ingest` | `test_22_ingest.py` | ingest pipelines and processors, search pipelines |
| `fulltext` | `test_31_fulltext.py` | match family, multi_match, query_string, intervals, span queries |
| `queries` | `test_32_queries.py` | term-level, bool, function_score, nested, join, geo, percolate |
| `search_api` | `test_33_search_api.py` | sort, paging, scroll, PIT, highlight, collapse, rescore, msearch, templates |
| `parity` | `test_34_parity_errors.py` | mustache compile errors, control-character escaping, `field_sort` parse positions, date math rounding |
| `parity` | `test_35_parity_numbers_routing.py` | Murmur3 shard routing; Java `Double`/`Float.toString` text in aggs, sorts, fields, scores |
| `parity` | `test_36_parity_regex_formats.py` | `java.util.regex` in Painless and ingest, grok (Oniguruma), CBOR and YAML bodies and responses |
| `parity` | `test_37_parity_time_hash.py` | IANA time zones and DST in aggs, range queries, ingest; fingerprint hashes; Java base64 |
| `parity` | `test_38_parity_ingest_geo.py` | ingest mustache templates, geohash parsing and grids |
| `parity` | `test_39_parity_*.py` | cases found by the benchmark and by the Rust port: scheduled refresh, by-query conflicts, float precision, Kahan sums |
| `aggs` | `test_41_aggs_bucket.py`, `test_42_aggs_metric.py` | bucket, metric and pipeline aggregations |
| `scripting` | `test_43_scripting.py` | Painless, expressions, stored scripts, mustache |
| — | `test_50_suggester.py` | term, phrase and completion suggesters (contexts, fuzzy, collate, errors) |
| `analysis` | `test_51_analysis.py` | analyzers, tokenizers, token and char filters |
| `concurrency` | `test_61_concurrency.py` | parallel writes, optimistic concurrency, races with admin calls, alias swaps, scroll/PIT snapshots, load |
| `http` | `test_62_tasks_http.py` | async tasks (`wait_for_completion=false`, `_tasks`, `_rethrottle`, cancel), compression, content types, URL encoding, query-string and header handling |
| `documents` | `test_63_refresh_visibility.py` | what search, count, scroll, PIT and by-query APIs see before a refresh |
| `types` | `test_71_field_types.py` | field types and mapping parameters |
| `knn` | `test_72_knn.py` | `knn_vector` mappings, knn query (filters, radial, nested), `knn_score` and painless vector functions |
| `i18n` | `test_80_languages.py` | ~60 scripts, language analyzers, Unicode corner cases |
| `parity`, `mapping`, `smoke` | `test_00`–`test_90` | the original smaller suites |

Opt-in suites that need more than one server process:

| Marker | File | How to run |
|---|---|---|
| `persistence` | `test_95_persistence.py` | `OS_RESTART_CMD="docker compose restart go" OS_PORT=9291 pytest -m persistence` |
| `multinode`, `crossdc` | `test_96_multinode.py`, `test_97_cross_dc.py` | `servers/opensearch-cluster.sh up` — see the script header |
| `server_config` | `test_98_server_config.py` | `SLOP_TEST_BINARY=/path/to/slopensearch pytest -m server_config` |

### Adding a test

A test may only encode what real OpenSearch does. Write it, prove it against the
reference, and re-record the reference answers of that file:

```bash
make ref-test ARGS=tests/test_41_aggs_bucket.py
make ref-record ARGS=tests/test_41_aggs_bucket.py
```

This is the one task that needs the reference OpenSearch running (Docker, ~2 GB RAM).

Use unique index names (the `index_factory` fixture does this), clean up anything
cluster-wide you create, and don't depend on timing or test order.

## Reference answers

Every HTTP exchange the suite has with the real OpenSearch 3.9.0 is recorded in
`tests/reference/<test file>.jsonl`: request, body, status code and response, per test.
Working on a server never needs a running OpenSearch:

```bash
make ref-show T=terms_order                          # tests whose name contains the text
make ref-show T=test_41_aggs_bucket.py::test_terms_order_by_count
make go-test TB=short ARGS="-k terms_order"          # failures print the reference exchange
```

The files are plain JSON lines, so `grep` works on them too. Index names carry random
suffixes and differ from your run; long bodies are cut at 8000 characters.

When tests change, the recording is refreshed against the real OpenSearch with
`make ref-record` (all files, about a minute) or `make ref-record ARGS=tests/<file>.py`.

## Reference OpenSearch

`compose.yaml` runs the official `opensearchproject/opensearch:3.9.0` image — the full
distribution with all bundled plugins — with the security plugin disabled, because the
suite talks plain HTTP, and its data kept in RAM (~1.5 GB image, ~2 GB RAM). You need it
only to add or change tests, or to try requests no test makes. More than 4 test workers
overload its cluster manager and requests start timing out.

## Layout

```
compose.yaml           reference OpenSearch, both servers, the test runner
Makefile               all developer commands (make help)
servers/go/            Go implementation
servers/rust/          Rust implementation
servers/*.sh           helpers: restart a server, run a local multi-node topology
tests/                 the compatibility suite (pytest + httpx)
tests/reference/       recorded answers of the real OpenSearch, per test
bench/                 benchmarks: OSB workloads and own harness, scorecard, history.jsonl
docs/engine-design.md  index-backed query execution (inverted index, columns, top-k)
scripts/score.py       pass rate per test file
scripts/ref.py         show and re-record the reference answers
scripts/profile.sh     CPU profile of a running Rust server (make profile)
docs/logo/             logo and icon (SVG)
```

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Security issues: [SECURITY.md](SECURITY.md).

## Ports

| Port | Service | Override in `.env` |
|---|---|---|
| 9290 | reference OpenSearch | `OPENSEARCH_PORT` |
| 9291 | SlopenSearch (Go) | `GO_PORT` |
| 9292 | SlopenSearch (Rust) | `RUST_PORT` |

The servers themselves listen on `127.0.0.1:9200` by default; set `HOST` and `PORT` to
change that (the Docker images use `HOST=0.0.0.0`, published on localhost only).

## License

[Apache License 2.0](LICENSE).

SlopenSearch is an independent project. It is not affiliated with, endorsed by or
sponsored by the OpenSearch Project or the Linux Foundation. OpenSearch is a trademark
of LF Projects, LLC; the name is used here only to describe API compatibility.
