# Tech Debt

Tracked small fixes and cleanups deferred from PRs and reviews.

## Templates: `_simulate` and `_simulate_index` settings rendering

- **Context:** PR #6 fixed `templateSettingsView` / `template_settings_view` to use `settingsToNested` / `settings_to_nested` and preserve list settings in `GET /_template` (as well as `GET /_index_template` and `GET /_component_template`), but `_simulate` and `_simulate_index` still render `composed.settings` with the old flat map + `ValueString` loop.
- **Where:**
  - Go: `servers/go/internal/httpapi/templates.go` (`simulateTemplate` around lines 785–792, `simulateForIndex` around lines 812–819)
  - Rust: `servers/rust/src/http/templates.rs` (`simulate_template` around lines 863–874, `render_simulate` around lines 918–929)
- **Fix:** Replace the manual `inner` loop with `settingsToNested(composed.settings)` (Go) and `settings_to_nested(&composed.settings)` (Rust) so nested settings and list settings (e.g. `analysis.analyzer.*.filter`) render properly in simulation responses.
- **Tests:** Add a test in `tests/test_11_index_admin.py` simulating a template with nested and list settings, verified against OpenSearch 3.9.0 (`make ref-test`).

## Mappings: follow-ups from PR #7

- **Go — redundant `ExpandDottedObject` calls on nested objects:**
  - **Where:** `servers/go/internal/mapping/fields.go` (`indexObjectMap`)
  - **Issue:** `ExpandDottedObject(src)` is called at every recursive level of `indexObjectMap`, even though `hasDottedKeys` already traverses the entire subtree recursively (and `expandDottedObjectCopy` expands all nested maps/slices). On deeply nested documents this causes `O(depth)` redundant scans.
  - **Fix:** Call `ExpandDottedObject` once at the root (`path == ""` or in `BuildDocValues` before calling `indexObjectMap`).

- **Go — `copy_to` dotted target intermediate non-object conflict:**
  - **Where:** `servers/go/internal/mapping/fields.go` (`indexObjectMap`, `copy_to` target creation loop)
  - **Issue:** If an intermediate path segment of a `copy_to` target already exists as a scalar/non-object mapping (e.g., `meta` is `keyword` and `copy_to: "meta.copied"`), Rust returns 400 (`can't merge a non object mapping [meta] with an object mapping`), while Go silently attaches `"properties"` to the existing node.
  - **Fix:** Check `isObjectMappingDef(node)` (like `insertDottedProperty` / Rust's `insert_dynamic_prop`) and return `dottedConflict(part)` on mismatch.

- **Rust — `missing_copy_targets` cloning on every `copy_to`:**
  - **Where:** `servers/rust/src/mapping/fields.rs` (`index_object_map`)
  - **Issue:** `self.missing_copy_targets.push((t.clone(), self.dyn_setting.clone(), v.clone()))` pushes and clones `v` for every `copy_to` target on every document, even when the target field already exists in the index mapping.
  - **Fix:** Track known root field paths (or check a precomputed set of existing field paths on `IndexCtx`) so `missing_copy_targets` only records targets that are actually missing.

- **Go & Rust — `NormalizeMapping` / `normalize_mapping_params` touching `script.params`:**
  - **Where:** `servers/go/internal/mapping/normalize.go`, `servers/rust/src/http/shared.rs`
  - **Issue:** Skips `_meta`, but does not skip `script` / `params` inside `runtime` field definitions; a string script param whose name collides with `boolParams` (e.g. `"store": "true"`) would be converted to a boolean.
  - **Fix:** Skip `"script"` (or `"runtime"`) subtrees when normalizing mapping boolean parameters.

## Aggregations: follow-ups from PR #8

- **Go — floating-point drift in `histogramDocKeys` over fractional intervals:**
  - **Where:** `servers/go/internal/aggs/aggs.go` (`histogramDocKeys`)
  - **Issue:** `for k := bucketOf(lo); k <= bucketOf(hi); k += interval` can accumulate float rounding error on non-power-of-two fractional intervals (e.g. `interval: 0.1` over `float_range` / `double_range`) and miss the final bucket.
  - **Fix:** Iterate by integer bucket index (`for i := startIdx; i <= endIdx; i++ { k := float64(i)*interval + offset ... }`), matching Rust's `for ki in bucket_of(lo)..=bucket_of(hi)`.

- **Go & Rust — `TextFieldWithoutFielddata` / `text_field_without_fielddata` edge cases:**
  - **Where:** `servers/go/internal/aggs/aggs.go` (`TextFieldWithoutFielddata`), `servers/rust/src/aggs/mod.rs` (`text_field_without_fielddata`)
  - **Issue:**
    - `missing` aggregations on a `text` field do not require `fielddata` in OpenSearch, but currently have a top-level `"field"` key and would be flagged as a shard failure.
    - `multi_terms` (`terms: [{"field": ...}]`) and `composite` (`sources: [{...: {"terms": {"field": ...}}}]`) nest their field references deeper than `b["field"]`, so they are not caught by the per-index pre-check.
  - **Fix:** Exempt `"missing"` alongside `"significant_text"`, and inspect `terms` / `sources` for `multi_terms` and `composite` when checking per-index text fielddata failures.

## Terms lookups & script updates: follow-ups from PR #9

- **Go & Rust — `checkLookups` / `check_lookups` with alias lookups and non-search endpoints:**
  - **Where:** `servers/go/internal/httpapi/index_access.go` (`checkLookups`), `servers/rust/src/http/security.rs` (`check_lookups`), plus `_count`, `_explain`, `_reindex`, and `tasks_async` handlers.
  - **Issue:** `checkLookups` / `check_lookups` checks `GET` permission against the literal `lookup["index"]` name rather than the concrete index an alias resolves to, and `_count`, `_explain`, `_reindex`, and async by-query do not call `checkLookups` / `check_lookups` before resolving terms lookups.
  - **Fix:** Resolve aliases to their underlying concrete index when authorizing cross-index lookups, and call `checkLookups` / `check_lookups` in `_count`, `_explain`, `_reindex`, and async by-query.

- **Go — ingest `script` processor numbers in `keyword` fields:**
  - **Where:** `servers/go/internal/ingest/processors_extra.go` (script processor, lines ~1065–1067)
  - **Issue:** Writes `painless.ToJSON(e.Value)` directly into `env.source` without converting `int64` / `painless.JSONFloat32` to `json.Number` (unlike `runUpdateScriptCtx` in PR #9), so an ingest script setting a number on a `keyword` (or `text`) field will fail with `mapper_parsing_exception ... malformed`.
  - **Fix:** Share `scriptNumbersAsJSON` (e.g. in `painless` or `jsonv`) and apply it when writing script results back into `env.source`.

- **Go & Rust — document `GET` through a multi-index alias:**
  - **Issue:** Noted in PR #9: a document `GET` through an alias spanning multiple indices returns the first or write index's document on both servers, whereas OpenSearch refuses it with 400 `illegal_argument_exception` (`alias [...] has more than one index associated with it [...], can't execute a single index op`), even when one index has `is_write_index: true`.
  - **Fix:** Reuse the single-index alias resolution / error check for document `GET` / `_source` endpoints.

- **Go — realtime `GET` right after `_update_by_query` returns stale `_source`:**
  - **Where:** `servers/go/internal/httpapi/byquery.go`
  - **Issue:** Noted in PR #9: immediately after `_update_by_query`, a realtime `GET` returns the pre-update `_source` even though `_search` sees the updated document.
  - **Fix:** Ensure `_update_by_query` updates the realtime document store (and `RawDocs` / `Pending` state) consistently with single-doc `_update`.

- **Go & Rust — `_update` `_shards.total` with replicas:**
  - **Issue:** Noted in PR #9: `_update` reports `_shards.total` as `1` (Go) or `0` (Rust) where OpenSearch reports `2` for an index with 1 replica.
  - **Fix:** Compute `_shards.total` in `_update` from the index's shard + replica count (`docWriteShards`).
