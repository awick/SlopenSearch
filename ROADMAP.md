# Roadmap

Planned work that is bigger than a single fix. Both servers get each item; the test
suite stays the specification, so every item starts with tests verified against a real
OpenSearch 3.9.0.

## Security: authentication and TLS

Both servers support HTTPS with optional client certificates and Basic Auth with
scoped roles for cluster monitoring, document reads, search, document writes
and bulk. The [single-node deployment guide](docs/single-node.md) describes
the supported grants and offline backup and restore.

- Extend scoped authorization to PIT and scroll, search templates and by-query
  writes. Pass the requesting user's permissions into wrapper and stored query
  evaluation.
- Expand compatibility tests against the OpenSearch Security plugin to cover
  richer authorization and `authinfo` fields.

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
  numeric/date and geo indexes, and bounded sorting. Rust has write-time inverted
  indexes, column-backed sorting and aggregations, and direct evaluation (see
  [docs/engine-design.md](docs/engine-design.md)). Both have compact float32 vector
  indexes with HNSW. Profile text scoring and first-query costs in Go, and measure
  recall, latency and memory for larger vector corpora in both engines.
- **Memory.** Both engines have a parent memory circuit breaker that answers `429`.
  Go has compact `_source`, and Rust stores one parsed source for bulk writes.
  Measure peak RSS and breaker behavior on the 120,000- and 1,000,000-document
  GeoNames runs under the same CPU and memory limits.
- **Per-index concurrency.** Go has per-index locks for common single-index requests.
  The [mixed-load measurements](docs/benchmarks.md#2026-12-16-geonames-and-mixed-reads-and-writes)
  show that Rust searches still wait on writes to other indices. A concrete-index
  search can now use the shared store lock when that index is refreshed. Break up
  the store-wide write lock to reduce the tail latency under mixed load.
- **Write path.** Both Go and Rust now use incremental operation-based WAL journaling
  (`O(changed)` per request instead of full-state diffs) and support
  `index.translog.durability: async` (and `SLOP_TRANSLOG_DURABILITY=async`) with 5 s
  background sync and flush on graceful shutdown.
- **Lifecycle & cancellation.** Graceful `SIGTERM`/`SIGINT` shutdown and search
  cancellation on client disconnect are implemented in both servers.

## Exact aggregations at scale

- `cardinality`: OpenSearch-compatible HyperLogLog++ (Murmur3 x64_128 + bias tables)
  is implemented in both servers.
- `percentiles`: both engines have t-digest and HDR implementations. Compare them
  with OpenSearch on large inputs, skewed distributions and multi-shard reductions.
