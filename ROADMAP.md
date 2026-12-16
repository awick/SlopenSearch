# Roadmap

Planned work that is bigger than a single fix. Both servers get each item; the test
suite stays the specification, so every item starts with tests verified against a real
OpenSearch 3.9.0.

## Security: authentication and TLS

Both servers support HTTPS with optional client certificates and Basic Auth with
scoped roles for cluster monitoring, document reads, search (including PIT, scroll,
search templates, wrapper and percolate queries), document writes, by-query writes,
and bulk, plus `authinfo` attributes, tenants and `securitytenant` header support.
The [single-node deployment guide](docs/single-node.md) describes the supported
grants and offline backup and restore.

- Expand compatibility tests against the OpenSearch Security plugin as needed for
  additional admin/index-management role scopes.

## Multiple nodes

Both servers are single-node; `test_96_multinode.py` and `test_97_cross_dc.py` are not
implemented. In the 2026-12-16 reference run, all 52 `TestTopology` and
`TestCoordinating` cases passed on a four-node OpenSearch 3.9.0 cluster.

- Start with `TestTopology` in `test_96_multinode.py`. Give each node a persistent
  identity, discover peers over a separate authenticated transport, and persist
  the voting configuration and election term. All nodes should report the same
  committed cluster UUID and manager. A partition without a voting majority
  must stop acknowledging cluster-state changes.
- Replicate index metadata through the elected manager, then route writes to the
  allocated primary. Track each replica's last applied sequence number so a
  promoted replica can continue confirmed writes. Use `TestCoordinating` and
  `TestAllocation` to check metadata visibility, routing, replica recovery and
  `wait_for_active_shards` before enabling automatic primary promotion.
- Add shard-level search fan-out, partial failures and result reduction. Then
  exercise node loss and recovery with the rest of `test_96_multinode.py`.
- Add zone awareness and cross-cluster features after the same-cluster failure
  cases pass, using `test_97_cross_dc.py` for the acceptance cases.

## Performance

The benchmark harness is in [bench/](bench/README.md); the first report, from a busy
machine, is [docs/benchmarks.md](docs/benchmarks.md); it includes standard
opensearch-benchmark workloads (geonames) and a ratio scorecard per commit
(`make bench-quick`, `make bench-history`). Ordered by impact:

- **Inverted index, doc values, and k-NN.** Go has text and keyword postings,
  compact pointer-free BM25 term-frequency/doc-length stats (`TextFieldStats`)
  shared with candidate postings, per-request query-token caching, numeric/date
  and geo indexes, and bounded sorting. Rust has write-time inverted indexes,
  column-backed sorting and aggregations, and direct evaluation (see
  [docs/engine-design.md](docs/engine-design.md)). Both have compact float32 vector
  indexes with HNSW. Measure recall, latency and memory for larger vector corpora
  in both engines.
- **Memory.** Both engines have a parent memory circuit breaker that answers `429`.
  Go has compact `_source`, and Rust stores one parsed source for bulk writes.
  Measure peak RSS and breaker behavior on the 120,000- and 1,000,000-document
  GeoNames runs under the same CPU and memory limits.
- **Per-index concurrency.** Go has per-index locks for common single-index requests.
  Rust now prepares single-index bulk requests (JSON parsing and doc-value
  computation) outside the store write lock and builds inverted-index postings
  under a shared read lock, reducing mixed-load search p95 from 20.7 to 3.9 ms
  and p99 from 52.6 to 16.2 ms (on two 20,000-document indices). Further
  per-index locking can be added for WAL persistence and multi-index writes.
- **Write path.** Both Go and Rust now use incremental operation-based WAL journaling
  (`O(changed)` per request instead of full-state diffs) and support
  `index.translog.durability: async` (and `SLOP_TRANSLOG_DURABILITY=async`) with 5 s
  background sync and flush on graceful shutdown.
- **Lifecycle & cancellation.** Graceful `SIGTERM`/`SIGINT` shutdown and search
  cancellation on client disconnect are implemented in both servers.

## Exact aggregations at scale

- `cardinality`: OpenSearch-compatible HyperLogLog++ (Murmur3 x64_128 + bias tables)
  is implemented in both servers.
- `percentiles`: both engines have t-digest and HDR implementations, verified
  identically against each other on 40,000-document 5-shard uniform, skewed, and
  bimodal distributions in `bench/scale_checks.py` (see [docs/benchmarks.md](docs/benchmarks.md)).
