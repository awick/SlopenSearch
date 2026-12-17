# OpenSearch Dashboards (Kibana) Compatibility Test

This document defines the end-to-end UI compatibility test suite for **OpenSearch Dashboards**
running against **SlopenSearch** (both **Go** and **Rust** implementations).

## Setup

- **Backend**: SlopenSearch Go or Rust native binary listening on `0.0.0.0:19200` (in-memory or fresh data dir).
- **Frontend**: `opensearchproject/opensearch-dashboards` running in Docker with:
  - `OPENSEARCH_HOSTS=["http://host.docker.internal:19200"]` (or `--network host`)
  - `DISABLE_SECURITY_DASHBOARDS_PLUGIN=true`
- **Verification**: Every scenario is executed interactively in a real Chrome browser, verifying both
  the rendered UI state and zero unexpected 4xx/5xx backend errors.

## Test Scenarios (10 Core Use Cases)

### 1. Startup & `.kibana` Bootstrap
- Start OpenSearch Dashboards pointing at a fresh SlopenSearch instance.
- Verify Dashboards completes `.kibana` index creation/migration and loads the home page with HTTP 200.

### 2. Dev Tools → Console
- Open **Management → Dev Tools**.
- Run:
  - `GET /`
  - `GET /_cat/indices?v`
  - `PUT /demo-logs` with explicit mapping (`@timestamp` date, `level` keyword, `service` keyword, `latency_ms` integer, `message` text)
  - `POST /demo-logs/_bulk` inserting 20+ sample log documents spanning the last few hours (`info`, `warn`, `error` across `auth`, `billing`, `search`, `gateway` services).
- Verify 200 OK responses and `"errors": false` on bulk ingest.

### 3. Index Pattern Creation
- Open **Stack Management → Index Patterns → Create index pattern**.
- Enter `demo-logs*`, verify matching index `demo-logs` is detected.
- Select `@timestamp` as the Time field and create the pattern.
- Verify fields and types load cleanly (`_field_caps` / `_mapping`).

### 4. Discover: Timeline & Document Table
- Open **Discover** with `demo-logs*`.
- Verify the time histogram (`date_histogram`) and document table render with the expected hit count.
- Switch the time range (e.g. `Last 24 hours` / `Last 7 days`) and verify hits update cleanly.

### 5. Discover: DQL Search & Interactive Filters
- Run a DQL query in the search bar (e.g. `level: "error"` and a full-text query on `message`).
- Click `+` (Filter for value) and `-` (Filter out value) on a field in the document table/sidebar.
- Verify hit counts and displayed rows match the active query and filter pills.

### 6. Discover: Columns, Sorting & Document Inspector
- Add `service`, `level`, and `latency_ms` as table columns.
- Sort the table by `latency_ms` descending/ascending.
- Expand a document row and inspect both **Table** and **JSON** views.

### 7. Saved Search
- Save the current Discover search as `Error Logs Search`.
- Reload the page / navigate away, then re-open `Error Logs Search` from Discover.
- Verify query, columns, and hits are restored from `.kibana`.

### 8. Visualize (Bar Chart & Metric)
- Open **Visualize → Create visualization**:
  1. **Vertical Bar**: Y-axis `Count`, X-axis `Terms` on `service` → save as `Logs by Service`.
  2. **Metric**: `Average` of `latency_ms` → save as `Avg Latency`.
- Verify both charts render accurate aggregated values and save without errors.

### 9. Dashboard Assembly & Cross-Filtering
- Open **Dashboard → Create dashboard**.
- Add `Logs by Service`, `Avg Latency`, and `Error Logs Search`.
- Save as `Demo Service Dashboard` and reload the page.
- Click a bar in `Logs by Service` (or apply a filter) and verify cross-filtering updates the Metric and Saved Search panels.

### 10. Saved Objects Management & Export
- Open **Stack Management → Saved Objects**.
- Verify `demo-logs*` (index-pattern), `Error Logs Search` (search), `Logs by Service` & `Avg Latency` (visualization), and `Demo Service Dashboard` (dashboard) are all listed.
- Export all objects to NDJSON and verify the export succeeds cleanly.

## Running the Automated Tests

Two Playwright suites run end-to-end in headless Chrome against a live OpenSearch Dashboards 3.9.0 instance:

- **10-scenario smoke suite**: [`scripts/test_dashboards.py`](../scripts/test_dashboards.py)
- **100-scenario full compatibility suite**: [`scripts/test_dashboards_100.py`](../scripts/test_dashboards_100.py) (10 groups × 10 scenarios)

```bash
# 1. Start SlopenSearch (Go or Rust) on :19200
HOST=127.0.0.1 PORT=19200 SLOP_IN_MEMORY=true ./slopensearch

# 2. Start OpenSearch Dashboards 3.9.0 on :15601
docker run -d --name slop-dashboards --network host \
  -e 'OPENSEARCH_HOSTS=["http://127.0.0.1:19200"]' \
  -e 'DISABLE_SECURITY_DASHBOARDS_PLUGIN=true' \
  -e 'SERVER_HOST=127.0.0.1' -e 'SERVER_PORT=15601' \
  opensearchproject/opensearch-dashboards:3.9.0

# 3. Execute all 100 UI & API scenarios (or filter with --groups 1,2,3)
python3 scripts/test_dashboards_100.py --url http://127.0.0.1:15601 --groups all
```

## Issues Found & Fixed During Testing

1. **`_mget` alias resolution (Go & Rust)**: `POST /.kibana/_mget` (used by Dashboards
   `/api/saved_objects/_bulk_get`) looked up concrete index names only and returned `404` for
   `.kibana` → `.kibana_1`. Fixed via `resolveReadTarget` / `resolve_read_target` + regression test
   `test_mget_resolves_alias` in `tests/test_21_documents.py`.
2. **Root `GET /_mapping` and `GET /_mappings` (Go & Rust)**: Dev Tools Console autocomplete
   queries `GET /_mapping` without an index prefix, which previously failed with
   `400 invalid_index_name_exception`. Fixed + regression test `test_get_mapping_all_indices_root`
   in `tests/test_11_index_admin.py`.
3. **`GET /_plugins/_query/_datasources` & unknown `/_plugins/*` (Go & Rust)**: Dashboards calls
   `/api/dataconnections` on every page; returning `400 invalid_index_name_exception` triggered UI
   error banners. Now returns `200 []` for `/_plugins/_query/_datasources` and `404 no_handler_found`
   for unknown `/_plugins/*` paths.
4. **Millisecond `timeout` query parameter (Rust)**: `servers/rust/src/http/search.rs` stripped 1
   character instead of 2 for the `"ms"` suffix (hardcoding only `"1ms"`), causing Discover and
   Visualize queries with `?timeout=30000ms` to fail with `400 failed to parse [30000ms]`. Fixed +
   regression test `test_timeout_milliseconds` in `tests/test_33_search_api.py`.

## 100-Scenario Suite Results (2026-12-17, OpenSearch Dashboards 3.9.0)

| Group | Scenarios | Go | Rust | Coverage |
|---|---|---:|---:|---|
| 1. Bootstrap, Health & Advanced Settings | 1–10 | **10/10** | **10/10** | `.kibana_1`, `/api/status`, Home, capabilities, dataconnections, settings CRUD, dark mode |
| 2. Dev Tools Console | 11–20 | **10/10** | **10/10** | Console UI, `GET /`, `_cat/{indices,nodes,shards}`, `_mapping`, rich `_bulk`, `_analyze`, `_explain`, `_validate/query`, 404 errors |
| 3. Index Patterns & Field Caps | 21–30 | **10/10** | **10/10** | `resolve_index`, UI create, `_field_caps`, no-time pattern, dynamic refresh, formatters, Painless scripted fields, `_source` excludes, default index, type conflicts |
| 4. Discover: DQL, Lucene & Time Picker | 31–40 | **10/10** | **10/10** | Histogram + table, DQL exact/bool/range/wildcard/exists, Lucene `query_string`, 0-hit state, Quick/Relative/Absolute time ranges, `size=500` & `track_total_hits` |
| 5. Discover: Filters, Inspector & Saved Searches | 41–50 | **10/10** | **10/10** | `is`, `is not`, `is one of`, `is not one of`, `exists`/`does not exist`, `is between`, invert/delete pills, custom DSL, columns/JSON/multi-sort, Saved Search lifecycle |
| 6. Visualize: Core Charts & Aggregations | 51–60 | **10/10** | **10/10** | Vertical/Horizontal Bar, multi-series Line, stacked Area, Pie/Donut (`filters`), Metric (`avg`/`min`/`max`/`cardinality`/`percentiles`), Data Table, Tag Cloud, Markdown |
| 7. Visualize: Advanced Aggs, Geo & TSVB | 61–70 | **10/10** | **10/10** | `histogram`, `range`, `date_range`, `significant_terms`, nested sub-aggs, `top_hits`, `geohash_grid` + `geo_bounds`, Coordinate Map, TSVB, Vega-Lite |
| 8. Dashboards: Layout, Cross-Filtering & Sharing | 71–80 | **10/10** | **10/10** | 4-panel Dashboard, save & reload, cross-filtering, pin/unpin global filters, View ↔ Edit toggle, panel clone, title override, panel menu, save-as-copy, delete |
| 9. Index Management & Saved Objects Lifecycle | 81–90 | **10/10** | **10/10** | Index Management UI, create/close/open/settings, aliases & atomic swap, component + index templates, data streams & `_rollover`, `_reindex`, Saved Objects UI & NDJSON export/import |
| 10. Edge Cases, Special Types & Concurrency | 91–100 | **10/10** | **10/10** | `nested` query, `ip` CIDR / `boolean` / `float`, arrays & nulls, Unicode/Cyrillic/emoji, 1,000-key `terms`, 30-day `min_doc_count=0`, 10-panel `_msearch` burst, `Europe/Kyiv` TZ, `_bulk_get` integrity, 0 unexpected 4xx/5xx |
| **Total** | **1–100** | **100/100** | **100/100** | **Zero unexpected HTTP 4xx/5xx on both backends** |

## 10-Scenario Core Smoke Results (2026-12-17, OpenSearch Dashboards 3.9.0)

| # | Scenario | Go | Rust | Notes |
|---|---|---|---|---|
| 1 | Startup & `.kibana` Bootstrap | **PASS** | **PASS** | `.kibana_1` migration in ~10 ms, HTTP 200 |
| 2 | Dev Tools → Console | **PASS** | **PASS** | `GET /`, `_cat/indices`, `PUT /demo-logs`, `_bulk` (12 docs) |
| 3 | Index Pattern Creation | **PASS** | **PASS** | `demo-logs*` with `@timestamp` and all mapped fields |
| 4 | Discover: Timeline & Document Table | **PASS** | **PASS** | 12 hits + `date_histogram` + table |
| 5 | Discover: DQL Search & Filters | **PASS** | **PASS** | `level:"error"` (4), `message:timeout` (4), filter `service=auth` (3) |
| 6 | Discover: Columns, Sorting & JSON | **PASS** | **PASS** | `service`/`level`/`latency_ms` columns, Table & JSON inspector |
| 7 | Saved Search | **PASS** | **PASS** | Saved & reloaded `Error Logs Search` (4 hits) |
| 8 | Visualize (Bar & Metric) | **PASS** | **PASS** | `Logs by Service` (Terms) + `Avg Latency` (`155.75`) |
| 9 | Dashboard & Cross-Filtering | **PASS** | **PASS** | 3 panels saved, reloaded, cross-filtered to `billing` (`avg=245`) |
| 10 | Saved Objects & Export | **PASS** | **PASS** | All 5 objects listed; NDJSON export returned 6 lines |
