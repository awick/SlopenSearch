# Roadmap

Planned work that is bigger than a single fix. Both servers get each item; the test
suite stays the specification, so every item starts with tests verified against a real
OpenSearch 3.9.0.

## Security: authentication and TLS

Today both servers speak plain HTTP and accept every request, so they must stay on
localhost or a trusted network. This is the main blocker for real use.

- TLS on the HTTP port (certificate and key from files, optional client certificates).
- HTTP basic authentication with users and roles, compatible with the request and error
  shapes of the OpenSearch security plugin (`401` with `WWW-Authenticate`, `403`
  `security_exception`), and `_plugins/_security/authinfo`.
- Index- and cluster-level permissions per role.
- Tests: a new opt-in suite run against the reference OpenSearch with the security plugin
  enabled.

## Multiple nodes

Both servers are single-node; `test_96_multinode.py` and `test_97_cross_dc.py` are not
implemented.

- Node discovery and cluster-manager election; cluster state published to all nodes.
- Primary and replica shards, shard allocation and recovery, `number_of_replicas` > 0
  turning the cluster green.
- Request routing and coordination: fan-out search, per-shard failures, write
  replication, `wait_for_active_shards`.
- Cross-cluster search and replication for the cross-DC suite.

## Performance

The benchmark harness is in [bench/](bench/README.md); the first report, from a busy
machine, is [docs/benchmarks.md](docs/benchmarks.md); it includes standard
opensearch-benchmark workloads (geonames) and a ratio scorecard per commit
(`make bench-quick`, `make bench-history`). Ordered by impact:

- **Inverted index, doc values, and k-NN.** Rust has phase 1–2 write-time inverted
  indexes, numeric/date/geo-latitude columns, and direct evaluation (see
  [docs/engine-design.md](docs/engine-design.md)); Go has keyword/text postings,
  ordinal caches, and bounded field sorting. Remaining: Rust phase 3 (sort columns,
  bucket aggregations from columns, broader direct results), Go eager indexing and
  numeric/geo columns, `geo_bounding_box` indexing, and compact float32 + HNSW k-NN.
- **Memory.** Go holds ~13x the source size in RAM, Rust ~45x; both are OOM-killed
  indexing 1M docs (0.73 GB) in 8 GB. Store raw `_source` bytes compactly without
  duplicating parsed trees, and add a memory circuit breaker that answers `429`
  instead of dying.
- **Per-index concurrency.** Both servers still use a store-wide `RwLock`/`RWMutex`
  for writes; move to per-index locks so writes to one index do not block searches of
  another.
- **Write path.** Go's journal still diffs the whole state after each write, so single
  updates slow down with index size; switch Go to operation-based journaling (done in
  Rust via `SeqNos` write log). `index.translog.durability: async` (and
  `SLOP_TRANSLOG_DURABILITY=async`) is now supported in both servers with 5 s
  background sync and flush on graceful shutdown.
- **Lifecycle & cancellation.** Graceful `SIGTERM`/`SIGINT` shutdown and search
  cancellation on client disconnect are implemented in both servers.

## Exact aggregations at scale

- `cardinality`: OpenSearch-compatible HyperLogLog++ (Murmur3 x64_128 + bias tables)
  is implemented in both servers.
- `percentiles`: match t-digest only for small inputs; port t-digest 3.x
  `MergingDigest` and HDR `DoubleHistogram`.
