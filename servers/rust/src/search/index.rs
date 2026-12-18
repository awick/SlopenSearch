//! Index-backed query execution (see docs/engine-design.md).
//!
//! Keeps the inverted index of an `Index` (`model::inverted`) in step with its
//! doc values, and turns a query into a *candidate set*: a superset of the
//! documents the query can match, computed from postings. The search loop
//! then runs the exact evaluator (`QueryCtx::eval`) on the candidates only, so
//! which documents match and how they score cannot drift from the scanning
//! implementation. Query shapes this module does not understand yield no
//! plan, and the caller scans every document as before.
//!
//! Field kinds: `Text` fields hold the index-time analysis of the field's
//! values (the tokens `QueryCtx::doc_tokens` produces), with term frequencies
//! and token counts for BM25; `Exact` fields hold the values as strings
//! (`value_scalar_string`), for keyword terms, prefixes and exists.

use std::collections::{HashMap, HashSet};
use std::sync::Arc;

use serde_json::{Map, Value};

use crate::jsonv::{to_f64, value_to_string};
use crate::mapping::fields::value_scalar_string;
use crate::mapping::{mapping_field_def, resolve_alias_field};
use crate::model::inverted::{FieldIndex, InvertedIndex, OrderMap};
use crate::model::Index;
use crate::search::analyzed::{FieldAnalyzer, Side};
use crate::search::eval::{match_idf, minimum_should_match, minimum_should_match_checked, MatchScorer, QueryCtx};
use crate::search::eval_extra::{GeoDistanceQuery, ScoreColumn, ScoreField};

static NULL: Value = Value::Null;

#[derive(Clone, Copy, PartialEq)]
pub enum Kind {
    Text,
    Exact,
    Numeric,
    /// Geo-point latitudes (in `nums`), for spatial prefilters.
    Geo,
    /// Geo-point longitudes, built on first use.
    GeoLon,
    /// Coordinates for documents with exactly one geo point.
    GeoDistance,
    /// Numeric aggregation values per document (`fwd`), from the stored source.
    Metric,
    /// First value read by a numeric scoring function, per document.
    ScoreNumber,
    /// First geo point read by a decay function, per document.
    ScoreGeo,
}

impl Kind {
    fn uses_geo_points(self) -> bool {
        matches!(self, Self::Geo | Self::GeoLon | Self::GeoDistance)
    }
}

fn field_key(kind: Kind, field: &str) -> String {
    match kind {
        Kind::Text => format!("t\u{1}{}", field),
        Kind::Exact => format!("k\u{1}{}", field),
        Kind::Numeric => format!("n\u{1}{}", field),
        Kind::Geo => format!("g\u{1}{}", field),
        Kind::GeoLon => format!("gl\u{1}{}", field),
        Kind::GeoDistance => format!("gd\u{1}{}", field),
        Kind::Metric => format!("a\u{1}{}", field),
        Kind::ScoreNumber => format!("s\u{1}{}", field),
        Kind::ScoreGeo => format!("sg\u{1}{}", field),
    }
}

fn parse_key(key: &str) -> (Kind, &str) {
    match key.split_once('\u{1}') {
        Some(("t", f)) => (Kind::Text, f),
        Some(("n", f)) => (Kind::Numeric, f),
        Some(("g", f)) => (Kind::Geo, f),
        Some(("gl", f)) => (Kind::GeoLon, f),
        Some(("gd", f)) => (Kind::GeoDistance, f),
        Some(("a", f)) => (Kind::Metric, f),
        Some(("s", f)) => (Kind::ScoreNumber, f),
        Some(("sg", f)) => (Kind::ScoreGeo, f),
        Some((_, f)) => (Kind::Exact, f),
        None => (Kind::Exact, key),
    }
}

fn schema(idx: &Index) -> (u64, u64) {
    (idx.mappings.generation(), idx.settings.generation())
}

/// What the terms of field `key` depend on besides the doc values: text
/// fields are analyzed with the analyzer the mapping and the analysis
/// settings select. A field whose signature changes is rebuilt.
fn signature(idx: &Index, key: &str) -> String {
    let (kind, field) = parse_key(key);
    match kind {
        Kind::Text => {
            let def = mapping_field_def(idx, field).map(|d| Value::Object(d.clone())).unwrap_or(Value::Null);
            format!("{}\u{1}{}\u{1}{}", idx.settings.generation(), resolve_alias_field(idx, field), def)
        }
        Kind::Exact | Kind::Numeric | Kind::Geo | Kind::GeoLon | Kind::GeoDistance
        | Kind::ScoreNumber | Kind::ScoreGeo => resolve_alias_field(idx, field),
        Kind::Metric => {
            // the aggregation reading of the source depends on the mapping
            let def = mapping_field_def(idx, field).map(|d| Value::Object(d.clone())).unwrap_or(Value::Null);
            let dynamic = idx.mappings.get("dynamic").cloned().unwrap_or(Value::Null);
            format!("{}\u{1}{}\u{1}{}", idx.settings.generation(), def, dynamic)
        }
    }
}

/// Whether index-backed execution is disabled (`SLOP_NO_INDEX=true`).
pub fn disabled() -> bool {
    static OFF: std::sync::OnceLock<bool> = std::sync::OnceLock::new();
    *OFF.get_or_init(|| std::env::var("SLOP_NO_INDEX").map(|v| v == "true" || v == "1").unwrap_or(false))
}

/// Whether searches also scan and report documents the index missed
/// (`SLOP_VERIFY_INDEX=true`, for testing).
pub fn verify() -> bool {
    static ON: std::sync::OnceLock<bool> = std::sync::OnceLock::new();
    *ON.get_or_init(|| std::env::var("SLOP_VERIFY_INDEX").map(|v| v == "true" || v == "1").unwrap_or(false))
}

/// Produces the terms of one document's values of an indexed field.
struct Indexer<'a> {
    kind: Kind,
    /// The doc values key (the field with aliases resolved).
    path: String,
    analyzer: Option<std::sync::Arc<FieldAnalyzer>>,
    ctx: QueryCtx<'a>,
}

impl<'a> Indexer<'a> {
    fn new(idx: &'a Index, key: &str) -> Self {
        let (kind, field) = parse_key(key);
        let ctx = QueryCtx::new(idx, "", &NULL);
        let analyzer = match kind {
            Kind::Text => Some(ctx.field_analyzer(field, None, Side::Index)),
            Kind::Exact | Kind::Numeric | Kind::Geo | Kind::GeoLon | Kind::GeoDistance
            | Kind::Metric | Kind::ScoreNumber | Kind::ScoreGeo => None,
        };
        Indexer { kind, path: resolve_alias_field(idx, field), analyzer, ctx }
    }

    fn add(&self, f: &mut FieldIndex, doc: u32, dv: &Map<String, Value>) {
        if self.kind == Kind::Numeric {
            if let Some(raw) = dv.get(&self.path) {
                match raw {
                    Value::Array(a) => f.add_numbers(doc, a),
                    other => f.add_numbers(doc, std::slice::from_ref(other)),
                }
            }
            return;
        }
        if matches!(self.kind, Kind::Geo | Kind::GeoLon) {
            // The same doc values used by the spatial query evaluator.
            if let Some(raw) = dv.get(&self.path) {
                let values = raw.as_array().map_or(std::slice::from_ref(raw), Vec::as_slice);
                add_geo_numbers(f, doc, self.kind, values.iter().filter_map(crate::mapping::geo::geo_point_of));
            }
            return;
        }
        f.add(doc, self.terms(dv));
    }

    fn terms(&self, dv: &Map<String, Value>) -> Vec<String> {
        let mut out = Vec::new();
        let Some(raw) = dv.get(&self.path) else { return out };
        let vals = match raw {
            Value::Array(a) => a.as_slice(),
            other => std::slice::from_ref(other),
        };
        for v in vals {
            match self.kind {
                Kind::Numeric | Kind::Geo | Kind::GeoLon | Kind::GeoDistance
                | Kind::Metric | Kind::ScoreNumber | Kind::ScoreGeo => {}
                Kind::Text => {
                    let s = match v {
                        Value::String(s) => std::borrow::Cow::Borrowed(s.as_str()),
                        other => std::borrow::Cow::Owned(value_scalar_string(other).unwrap_or_default()),
                    };
                    out.extend(self.ctx.terms_ref(self.analyzer.as_deref().unwrap(), &s));
                }
                Kind::Exact => {
                    if let Some(s) = value_scalar_string(v) {
                        out.push(s);
                    }
                }
            }
        }
        out
    }
}

fn add_geo_numbers(f: &mut FieldIndex, doc: u32, kind: Kind, points: impl Iterator<Item = (f64, f64)>) {
    let mut invalid = false;
    f.add_numeric_values(doc, points.map(|(lat, lon)| {
        invalid |= !crate::mapping::geo::valid_latlon(lat, lon);
        if kind == Kind::Geo { lat } else { lon }
    }));
    f.non_numeric |= invalid;
}

enum GeoPoints {
    Missing,
    Single((f64, f64)),
    Other(Vec<(f64, f64)>),
}

impl GeoPoints {
    fn decode(raw: Option<&Value>) -> Self {
        let Some(raw) = raw else { return Self::Missing };
        let values = raw.as_array().map_or(std::slice::from_ref(raw), Vec::as_slice);
        if let [value] = values {
            return crate::mapping::geo::geo_point_of(value)
                .map_or_else(|| Self::Other(Vec::new()), Self::Single);
        }
        Self::Other(values.iter().filter_map(crate::mapping::geo::geo_point_of).collect())
    }
}

fn fill_geo_points(kind: Kind, f: &mut FieldIndex, docs: &[(u32, String)], points: &[GeoPoints]) {
    if kind == Kind::GeoDistance {
        let Some(&(last, _)) = docs.last() else { return };
        f.geo_fwd.resize(last as usize + 1, None);
        for ((doc, _), point) in docs.iter().zip(points) {
            if let GeoPoints::Single(point) = point {
                f.geo_fwd[*doc as usize] = Some(*point);
            }
        }
    } else {
        for ((doc, _), points) in docs.iter().zip(points) {
            let values = match points {
                GeoPoints::Missing => continue,
                GeoPoints::Single(point) => std::slice::from_ref(point),
                GeoPoints::Other(points) => points.as_slice(),
            };
            add_geo_numbers(f, *doc, kind, values.iter().copied());
        }
    }
}

fn threads() -> usize {
    std::thread::available_parallelism().map(|n| n.get()).unwrap_or(1).min(16)
}

fn fill_forward<T: Send>(
    docs: &[(u32, String)],
    read: impl Fn(&String) -> Option<T> + Sync,
    mut set: impl FnMut(u32, Option<T>),
) {
    if docs.len() < 4096 {
        for (doc, id) in docs {
            set(*doc, read(id));
        }
    } else {
        use rayon::prelude::*;
        let values: Vec<_> = docs.par_iter().map(|(_, id)| read(id)).collect();
        for ((doc, _), value) in docs.iter().zip(values) {
            set(*doc, value);
        }
    }
}

/// Adds the documents `docs` (ascending doc numbers above every number of
/// the field, all live) to the field `key`; large batches are analyzed on
/// several threads, each building the postings of a contiguous chunk.
fn fill(idx: &Index, key: &str, f: &mut FieldIndex, docs: &[(u32, String)]) {
    let ix = Indexer::new(idx, key);
    if matches!(ix.kind, Kind::ScoreGeo | Kind::GeoDistance) {
        let Some(&(last, _)) = docs.last() else { return };
        f.geo_fwd.resize(last as usize + 1, None);
        let field = parse_key(key).1;
        let point = |id: &String| {
            let dv = idx.doc_values.get(id)?;
            let values = QueryCtx::lookup_slice(dv, &ix.path, field);
            if ix.kind == Kind::ScoreGeo {
                values.first().map(|value| crate::search::eval_extra::geo_pair(value).unwrap_or((0.0, 0.0)))
            } else if let [value] = values {
                crate::mapping::geo::geo_point_of(value)
            } else {
                None
            }
        };
        fill_forward(docs, point, |doc, point| f.geo_fwd[doc as usize] = point);
        return;
    }
    if matches!(ix.kind, Kind::Metric | Kind::ScoreNumber) {
        let field = parse_key(key).1;
        let value = |id: &String| {
            if ix.kind == Kind::Metric {
                idx.docs.get(id).and_then(|doc| crate::aggs::metric_column_value(idx, doc, field))
            } else {
                let values = idx.doc_values.get(id)?;
                QueryCtx::lookup_slice(values, &ix.path, field)
                    .first()
                    .map(|value| to_f64(value).unwrap_or(0.0))
            }
        };
        fill_forward(docs, value, |doc, value| f.set_fwd(doc, value));
        return;
    }
    let threads = threads();
    let min_chunk = if ix.kind == Kind::Text { 256 } else { 8192 };
    if docs.len() < 2 * min_chunk || threads < 2 {
        for (n, id) in docs {
            if let Some(dv) = idx.doc_values.get(id) {
                ix.add(f, *n, dv);
            }
        }
        return;
    }
    use rayon::prelude::*;
    let chunk = docs.len().div_ceil(threads * 2).max(min_chunk);
    // chunks in order, merged pairwise in parallel (each merge appends
    // the postings of higher doc numbers)
    let built = docs
        .par_chunks(chunk)
        .map(|part| {
            let ix = Indexer::new(idx, key);
            let mut local = FieldIndex::default();
            for (n, id) in part {
                if let Some(dv) = idx.doc_values.get(id) {
                    ix.add(&mut local, *n, dv);
                }
            }
            local
        })
        .reduce(FieldIndex::default, |mut a, b| {
            a.append(b);
            a
        });
    f.append(built);
}

/// Builds the fields `keys` over the documents `docs`, several fields at once.
fn fill_fields(idx: &Index, inv: &mut InvertedIndex, keys: &[String], docs: &[(u32, String)]) {
    use rayon::prelude::*;

    let mut taken: Vec<(String, FieldIndex)> = keys
        .iter()
        .map(|k| {
            let f = inv.fields.remove(k).unwrap_or_else(|| FieldIndex { sig: signature(idx, k), ..FieldIndex::default() });
            (k.clone(), f)
        })
        .collect();

    // Latitude, longitude and distance columns for one field can all use
    // the same decoded points when they are built or updated together.
    let mut geo_columns = HashMap::new();
    for key in keys {
        let (kind, field) = parse_key(key);
        if kind.uses_geo_points() {
            *geo_columns.entry(field).or_insert(0) += 1;
        }
    }
    let parallel = taken.len() > 1 && docs.len() >= 128;
    let geo_points: HashMap<_, Vec<_>> = geo_columns.into_iter()
        .filter(|&(_, count)| count > 1)
        .map(|(field, _)| {
            let path = resolve_alias_field(idx, field);
            let decode = |(_, id): &(u32, String)| {
                GeoPoints::decode(idx.doc_values.get(id).and_then(|dv| dv.get(&path)))
            };
            let points = if parallel {
                docs.par_iter().map(decode).collect()
            } else {
                docs.iter().map(decode).collect()
            };
            (field, points)
        })
        .collect();
    let fill_column = |(key, column): &mut (String, FieldIndex)| {
        let (kind, field) = parse_key(key);
        if let Some(points) = geo_points.get(field).filter(|_| kind.uses_geo_points()) {
            fill_geo_points(kind, column, docs, points);
        } else {
            fill(idx, key, column, docs);
        }
    };
    if parallel {
        taken.par_iter_mut().for_each(fill_column);
    } else {
        taken.iter_mut().for_each(fill_column);
    }
    for (k, mut f) in taken {
        f.sort_nums();
        inv.fields.insert(k, f);
    }
}

/// Numbers the documents `ids` that have doc values and adds them to every field.
fn add_docs<'a>(idx: &Index, inv: &mut InvertedIndex, ids: impl Iterator<Item = &'a String>) {
    let docs: Vec<(u32, String)> = ids
        .filter(|id| idx.doc_values.contains_key(*id))
        .map(|id| (inv.alloc(id), id.clone()))
        .collect();
    let keys: Vec<String> = inv.fields.keys().cloned().collect();
    fill_fields(idx, inv, &keys, &docs);
}

fn renumber(idx: &Index, inv: &mut InvertedIndex) {
    inv.reset_docs();
    // in index order (doc numbers then follow it until documents change)
    let mut seen: HashSet<&str> = HashSet::with_capacity(idx.doc_values.len());
    let mut ids: Vec<&String> = Vec::with_capacity(idx.doc_values.len());
    for id in idx.order.iter().chain(idx.doc_values.keys()) {
        if idx.doc_values.contains_key(id) && seen.insert(id.as_str()) {
            ids.push(id);
        }
    }
    add_docs(idx, inv, ids.into_iter());
    inv.numbered = true;
}

fn sync_locked(idx: &Index, inv: &mut InvertedIndex) {
    let sch = schema(idx);
    if inv.schema != sch {
        let stale: Vec<String> = inv.fields.iter().filter(|(k, f)| f.sig != signature(idx, k)).map(|(k, _)| k.clone()).collect();
        for k in stale {
            inv.fields.remove(&k);
        }
        inv.schema = sch;
        inv.eager = None;
    }
    let dirty = idx.doc_values.take_dirty();
    let docs_dirty = idx.docs.take_dirty();
    if dirty.all || docs_dirty.all || !inv.missing_known {
        inv.missing = idx.docs.keys().filter(|id| !idx.doc_values.contains_key(*id)).cloned().collect();
        inv.missing_known = true;
    } else {
        for id in dirty.ids.iter().chain(docs_dirty.ids.iter()) {
            if idx.docs.contains_key(id) && !idx.doc_values.contains_key(id) {
                inv.missing.insert(id.clone());
            } else {
                inv.missing.remove(id);
            }
        }
    }
    if dirty.all || docs_dirty.all || !inv.numbered {
        renumber(idx, inv);
        return;
    }
    if dirty.ids.is_empty() && docs_dirty.ids.is_empty() {
        return;
    }
    let mut ids: Vec<String> = dirty.ids.into_iter().chain(docs_dirty.ids).collect::<HashSet<String>>().into_iter().collect();
    ids.sort();
    for id in &ids {
        inv.kill(id);
    }
    add_docs(idx, inv, ids.iter());
    if inv.dead > 1024 && inv.dead > inv.live_count() {
        renumber(idx, inv);
    }
}

fn up_to_date(idx: &Index, inv: &InvertedIndex, keys: &[String]) -> bool {
    inv.numbered
        && inv.schema == schema(idx)
        && !idx.doc_values.is_dirty()
        && !idx.docs.is_dirty()
        && keys.iter().all(|k| inv.fields.get(k).is_some_and(|f| f.nums_ready()))
}

/// Builds the fields `keys` that are missing (the index is in sync).
fn build_missing(idx: &Index, inv: &mut InvertedIndex, keys: &[String]) {
    let missing: Vec<String> = keys.iter().filter(|k| !inv.fields.contains_key(*k)).cloned().collect();
    if !missing.is_empty() {
        let t0 = std::time::Instant::now();
        let docs: Vec<(u32, String)> = inv
            .ids
            .iter()
            .enumerate()
            .filter_map(|(n, id)| id.as_ref().map(|id| (n as u32, id.clone())))
            .collect();
        fill_fields(idx, inv, &missing, &docs);
        trace_dur(&format!("built {} fields of {} over {} docs", missing.len(), idx.name, docs.len()), t0);
    }
    for key in keys {
        if let Some(f) = inv.fields.get_mut(key) {
            f.sort_nums();
        }
    }
}

/// Brings the index up to date and builds the fields `keys` when missing.
fn ensure(idx: &Index, keys: &[String]) {
    {
        let inv = idx.inverted.0.read().unwrap_or_else(|e| e.into_inner());
        if up_to_date(idx, &inv, keys) {
            return;
        }
    }
    let mut inv = idx.inverted.0.write().unwrap_or_else(|e| e.into_inner());
    sync_locked(idx, &mut inv);
    build_missing(idx, &mut inv, keys);
    inv.touch();
}

/// Runs `f` on the up-to-date index with the fields `keys` built.
fn with_index<R>(idx: &Index, keys: &[String], f: impl FnOnce(&InvertedIndex) -> R) -> R {
    loop {
        ensure(idx, keys);
        let inv = idx.inverted.0.read().unwrap_or_else(|e| e.into_inner());
        if up_to_date(idx, &inv, keys) {
            return f(&inv);
        }
    }
}

/// The fields indexed at write time: every plain text, keyword, numeric and
/// date field of the mapping (others are built on first use).
fn eager_keys(idx: &Index) -> Vec<String> {
    let mut keys = Vec::new();
    let mut fields: Vec<(&String, &String)> = idx.field_types.iter().collect();
    fields.sort();
    for (field, ftype) in fields {
        let kind = match ftype.as_str() {
            "text" => Kind::Text,
            "keyword" => Kind::Exact,
            "integer" | "long" | "short" | "byte" | "float" | "double" | "half_float" | "date" => Kind::Numeric,
            "geo_point" => Kind::Geo,
            _ => continue,
        };
        if !plain_field(idx, field) || ftype_of(idx, field) != *ftype {
            continue;
        }
        keys.push(field_key(kind, field));
        if kind == Kind::Numeric {
            keys.push(field_key(Kind::Metric, field));
        }
    }
    keys
}

/// Brings the inverted index of `idx` up to date with its documents and
/// builds every eagerly indexed field (after writes and at startup), so the
/// first search does not pay for indexing.
pub fn index_now(idx: &Index) {
    if disabled() || idx.uuid.is_empty() || idx.closed {
        return;
    }
    {
        let inv = idx.inverted.0.read().unwrap_or_else(|e| e.into_inner());
        if inv.eager.as_ref().is_some_and(|(s, keys)| *s == schema(idx) && up_to_date(idx, &inv, keys)) {
            return;
        }
    }
    let mut inv = idx.inverted.0.write().unwrap_or_else(|e| e.into_inner());
    sync_locked(idx, &mut inv);
    let keys = match &inv.eager {
        Some((s, keys)) if *s == schema(idx) => keys.clone(),
        _ => {
            let keys = eager_keys(idx);
            inv.eager = Some((schema(idx), keys.clone()));
            keys
        }
    };
    build_missing(idx, &mut inv, &keys);
    inv.touch();
}

/// [`index_now`] for the indices a request may have changed.
pub fn after_write(store: &crate::model::Store) {
    for idx in store.indices.values() {
        index_now(idx);
    }
}

/// [`index_now`] for every index of the store, several indices at once.
pub fn index_all(store: &crate::model::Store) {
    let t0 = std::time::Instant::now();
    let mut list: Vec<&Index> = store.indices.values().collect();
    list.sort_by_key(|i| std::cmp::Reverse(i.docs.len()));
    use rayon::prelude::*;
    list.par_iter().for_each(|idx| index_now(idx));
    trace_dur(&format!("indexed {} indices", list.len()), t0);
}

fn trace_dur(label: &str, t0: std::time::Instant) {
    if trace_on() {
        eprintln!("[trace] {:>8.2} ms {}", t0.elapsed().as_secs_f64() * 1000.0, label);
    }
}

/// Whether every document has doc values (None: index-backed execution is off).
pub fn all_docs_have_values(idx: &Index) -> Option<bool> {
    if disabled() {
        return None;
    }
    Some(with_index(idx, &[], |inv| inv.missing.is_empty()))
}

// ------------------------------------------------------------------ plans

/// A superset of the documents a query can match.
#[derive(Clone)]
enum Plan {
    Empty,
    /// Every document.
    AllDocs,
    /// Documents with any of the terms.
    Any(String, Arc<[String]>),
    /// Documents with all of the terms.
    All(String, Arc<[String]>),
    /// Documents with a term starting with the prefix.
    Prefix(String, String),
    /// Documents with a value in the field.
    Exists(String),
    Ids(Vec<String>),
    /// Documents with a numeric value in [lo, hi].
    Range(String, f64, f64),
    /// Exact bounds for a numeric or date range query.
    ExactRange(String, f64, f64),
    /// Choose the more selective of two spatial axis ranges. The evaluator
    /// applies both bounds to each point in the candidate document.
    GeoBox(String, String, [f64; 4]),
    And(Vec<Plan>),
    Or(Vec<Plan>),
}

impl Plan {
    fn keys(&self, out: &mut Vec<String>) {
        match self {
            Plan::Any(k, _) | Plan::All(k, _) | Plan::Prefix(k, _) | Plan::Exists(k)
            | Plan::Range(k, _, _) | Plan::ExactRange(k, _, _) => {
                if !out.contains(k) {
                    out.push(k.clone());
                }
            }
            Plan::GeoBox(lat, lon, _) => {
                for key in [lat, lon] {
                    if !out.contains(key) {
                        out.push(key.clone());
                    }
                }
            }
            Plan::And(ps) | Plan::Or(ps) => ps.iter().for_each(|p| p.keys(out)),
            Plan::Empty | Plan::AllDocs | Plan::Ids(_) => {}
        }
    }
}

fn ftype_of(idx: &Index, field: &str) -> String {
    mapping_field_def(idx, field)
        .and_then(|d| d.get("type"))
        .and_then(|t| t.as_str())
        .unwrap_or("")
        .to_string()
}

/// Fields the index can serve directly: not an alias, not wildcarded, not
/// inside a nested object (those are evaluated per nested object).
fn plain_field(idx: &Index, field: &str) -> bool {
    !field.is_empty()
        && !field.contains('*')
        && !field.contains('?')
        && !field.contains('#')
        && !field.starts_with('_')
        && resolve_alias_field(idx, field) == field
        && crate::search::eval::nested_ancestor(idx, field).is_none()
}

fn score_field_key(idx: &Index, field: ScoreField<'_>) -> Option<String> {
    match field {
        ScoreField::Number(field) if plain_field(idx, field) => {
            match ftype_of(idx, field).as_str() {
                "byte" | "short" | "integer" | "long" | "unsigned_long"
                | "half_float" | "float" | "double" | "scaled_float" => Some(field_key(Kind::ScoreNumber, field)),
                _ => None,
            }
        }
        ScoreField::Geo(field) if plain_field(idx, field) && ftype_of(idx, field) == "geo_point" => {
            Some(field_key(Kind::ScoreGeo, field))
        }
        _ => None,
    }
}

fn keys_subset(m: &Map<String, Value>, allowed: &[&str]) -> bool {
    m.keys().all(|k| allowed.contains(&k.as_str()))
}

/// The plan of a `match` on a text field (also used by `multi_match`).
fn plan_match(ctx: &QueryCtx, field: &str, raw: &Value) -> Option<Plan> {
    let idx = ctx.idx;
    if !plain_field(idx, field) || ftype_of(idx, field) != "text" {
        return None;
    }
    let (text, opts) = crate::search::eval::query_text(raw);
    if let Some(m) = opts {
        if !keys_subset(m, &["query", "operator", "minimum_should_match", "boost", "_name", "analyzer", "auto_generate_synonyms_phrase_query"]) {
            return None;
        }
    }
    let qtokens = ctx.query_tokens(field, opts, &text);
    if qtokens.is_empty() {
        return Some(Plan::Empty);
    }
    if let FieldAnalyzer::Legacy(_) = *ctx.field_analyzer(field, None, Side::Search) {
        if !crate::search::eval::synonym_groups(idx, field).is_empty() {
            return None;
        }
    }
    if ctx.query_graph(field, opts, &text, Side::Search).is_some() {
        return None;
    }
    let operator = opts
        .and_then(|m| m.get("operator"))
        .and_then(|o| o.as_str())
        .unwrap_or("or")
        .to_lowercase();
    let key = field_key(Kind::Text, field);
    if qtokens.len() > 1 {
        if let Some(spec) = opts.and_then(|m| m.get("minimum_should_match")) {
            return match minimum_should_match_checked(spec, qtokens.len()) {
                Ok(n) if n >= qtokens.len() => Some(Plan::All(key, qtokens.into())),
                Ok(n) if n >= 1 => Some(Plan::Any(key, qtokens.into())),
                _ => None,
            };
        }
        if operator == "and" {
            return Some(Plan::All(key, qtokens.into()));
        }
    }
    Some(Plan::Any(key, qtokens.into()))
}

/// The plan of a `match` on a keyword field: `eval_match` compares the
/// normalized query text with each value (no analysis, one term).
fn plan_match_keyword(ctx: &QueryCtx, field: &str, raw: &Value) -> Option<Plan> {
    let idx = ctx.idx;
    if !plain_field(idx, field) {
        return None;
    }
    let def = mapping_field_def(idx, field)?;
    if def.get("split_queries_on_whitespace").and_then(|v| v.as_bool()) == Some(true) {
        return None;
    }
    let (text, opts) = crate::search::eval::query_text(raw);
    if let Some(m) = opts {
        if !keys_subset(m, &["query", "operator", "boost", "_name"]) {
            return None;
        }
    }
    let norm = crate::mapping::fields::normalize_query_value(idx, field, &Value::String(text));
    Some(Plan::Any(field_key(Kind::Exact, field), Arc::from([value_scalar_string(&norm).unwrap_or_default()])))
}

/// The plan of a `range` on a numeric or date field: the bounds parsed as the
/// evaluator parses them, widened so that rounding can only add candidates.
fn plan_range(ctx: &QueryCtx, field: &str, cond: &Map<String, Value>) -> Option<Plan> {
    let idx = ctx.idx;
    if !plain_field(idx, field) {
        return None;
    }
    if !keys_subset(cond, &["gte", "gt", "lte", "lt", "from", "to", "include_lower", "include_upper", "boost", "_name", "format", "time_zone", "relation"]) {
        return None;
    }
    let field_def = mapping_field_def(idx, field)?;
    let ftype = field_def.get("type").and_then(|t| t.as_str()).unwrap_or("");
    let is_float = matches!(ftype, "float" | "double" | "half_float");
    let is_date = ftype == "date";
    if !is_float {
        if !is_date && !matches!(ftype, "integer" | "long" | "short" | "byte") {
            return None;
        }
        if let Some((lo, hi)) = ctx.range_prep(field, cond).exact_numeric_bounds() {
            return Some(Plan::ExactRange(field_key(Kind::Numeric, field), lo, hi));
        }
    }
    let mut def = field_def.clone();
    if let Some(f) = cond.get("format").and_then(|v| v.as_str()) {
        def.insert("format".to_string(), Value::String(f.to_string()));
    }
    let tz = cond.get("time_zone").and_then(|r| r.as_str()).unwrap_or("").to_string();
    let bound = |v: &Value| -> Option<(f64, f64)> {
        if is_date {
            let a = to_f64(&crate::search::eval::parse_query_date(&def, v, &tz, false).ok()?)?;
            let b = to_f64(&crate::search::eval::parse_query_date(&def, v, &tz, true).ok()?)?;
            let slack = 2.0 * 86_400_000.0;
            Some((a.min(b) - slack, a.max(b) + slack))
        } else {
            let f = match v {
                Value::Number(n) => n.as_f64()?,
                Value::String(s) => s.trim().parse::<f64>().ok()?,
                _ => return None,
            };
            if !f.is_finite() || (ftype == "float" && !(f as f32).is_finite()) {
                return None;
            }
            let slack = (f.abs() * 0.01).max(1.0);
            Some((f - slack, f + slack))
        }
    };
    let pick = |a: &str, b: &str, c: &str| cond.get(a).filter(|v| !v.is_null()).or_else(|| cond.get(b).filter(|v| !v.is_null())).or_else(|| cond.get(c).filter(|v| !v.is_null()));
    let lo = match pick("gte", "gt", "from") {
        Some(v) => bound(v)?.0,
        None => f64::NEG_INFINITY,
    };
    let hi = match pick("lte", "lt", "to") {
        Some(v) => bound(v)?.1,
        None => f64::INFINITY,
    };
    if is_float {
        if let Some((lo, hi)) = ctx.range_prep(field, cond).exact_numeric_bounds() {
            return Some(Plan::ExactRange(field_key(Kind::Numeric, field), lo, hi));
        }
    }
    Some(Plan::Range(field_key(Kind::Numeric, field), lo, hi))
}

/// Conservative bounds for the spherical distance used by the evaluator.
fn plan_geo_distance(ctx: &QueryCtx, bm: &Map<String, Value>) -> Option<Plan> {
    use crate::mapping::geo::{geo_point_of, parse_distance_meters, valid_latlon};
    let (field, point) = geo_query_field(bm, &["distance", "distance_type"])?;
    if !plain_field(ctx.idx, field) || ftype_of(ctx.idx, field) != "geo_point" {
        return None;
    }
    let distance = parse_distance_meters(bm.get("distance")?)?;
    let (lat, lon) = geo_point_of(point)?;
    if !valid_latlon(lat, lon) || !distance.is_finite() || distance < 0.0 {
        return None;
    }
    let degrees = (distance / 6371008.8).to_degrees();
    let angular_bound = degrees * 1.01 + 0.001;
    let south = lat - angular_bound;
    let north = lat + angular_bound;
    if south <= -90.0 || north >= 90.0 {
        return Some(Plan::Range(field_key(Kind::Geo, field), south, north));
    }
    let longitude_span = (angular_bound.to_radians().sin() / lat.to_radians().cos())
        .clamp(0.0, 1.0).asin().to_degrees();
    let west = lon - longitude_span;
    let east = lon + longitude_span;
    let west = if west < -180.0 { west + 360.0 } else { west };
    let east = if east > 180.0 { east - 360.0 } else { east };
    Some(geo_box_plan(field, south, north, west, east))
}

fn plan_geo_box(ctx: &QueryCtx, bm: &Map<String, Value>) -> Option<Plan> {
    let (field, spec) = geo_query_field(bm, &["type"])?;
    if !plain_field(ctx.idx, field) || ftype_of(ctx.idx, field) != "geo_point" {
        return None;
    }
    let (north, west, south, east) = super::eval_extra::geo_box_bounds(spec.as_object()?)?;
    if north < south || !crate::mapping::geo::valid_latlon(north, west)
        || !crate::mapping::geo::valid_latlon(south, east)
    {
        return None;
    }
    Some(geo_box_plan(field, south, north, west, east))
}

fn geo_box_plan(field: &str, south: f64, north: f64, west: f64, east: f64) -> Plan {
    Plan::GeoBox(field_key(Kind::Geo, field), field_key(Kind::GeoLon, field), [south, north, west, east])
}

fn geo_query_field<'a>(bm: &'a Map<String, Value>, specific: &[&str]) -> Option<(&'a str, &'a Value)> {
    let mut fields = bm.iter().filter(|(k, _)| {
        !(matches!(k.as_str(), "boost" | "_name" | "validation_method" | "ignore_unmapped") || specific.contains(&k.as_str()))
    });
    let (field, value) = fields.next()?;
    fields.next().is_none().then_some((field.as_str(), value))
}

fn single(m: &Map<String, Value>) -> Option<(&String, &Value)> {
    m.iter().next()
}

thread_local! {
    /// Plans of the query nodes during one `candidates` call (the direct
    /// forms plan the clauses again), by node address.
    static PLANS: std::cell::RefCell<Option<Vec<(usize, Option<Plan>)>>> = const { std::cell::RefCell::new(None) };
}

fn plan(ctx: &QueryCtx, q: &Map<String, Value>) -> Option<Plan> {
    let addr = q as *const Map<String, Value> as usize;
    if let Some(hit) = PLANS.with(|m| m.borrow().as_ref().and_then(|v| v.iter().find(|e| e.0 == addr).map(|e| e.1.clone()))) {
        return hit;
    }
    let p = plan_node(ctx, q);
    PLANS.with(|m| {
        if let Some(v) = m.borrow_mut().as_mut() {
            v.push((addr, p.clone()));
        }
    });
    p
}

fn plan_node(ctx: &QueryCtx, q: &Map<String, Value>) -> Option<Plan> {
    let idx = ctx.idx;
    if q.len() != 1 {
        return None;
    }
    let (kind, body) = single(q)?;
    let bm = body.as_object();
    match kind.as_str() {
        "match_none" => Some(Plan::Empty),
        "match_all" => {
            if !keys_subset(bm?, &["boost", "_name"]) {
                return None;
            }
            Some(Plan::AllDocs)
        }
        "match" => {
            let bm = bm?;
            if bm.len() != 1 {
                return None;
            }
            let (field, val) = single(bm)?;
            crate::search::eval::validate_match_query(idx, field, val).ok()?;
            if ftype_of(idx, field) == "keyword" {
                return plan_match_keyword(ctx, field, val);
            }
            plan_match(ctx, field, val)
        }
        "match_phrase" => {
            let bm = bm?;
            if bm.len() != 1 {
                return None;
            }
            let (field, val) = single(bm)?;
            if !plain_field(idx, field) || ftype_of(idx, field) != "text" {
                return None;
            }
            let (text, opts) = crate::search::eval::query_text(val);
            if let Some(m) = opts {
                if !keys_subset(m, &["query", "boost", "_name", "slop", "analyzer"]) {
                    return None;
                }
                if m.get("slop").and_then(to_f64).is_some_and(|s| s < 0.0) {
                    return None;
                }
            }
            if ctx.query_graph(field, opts, &text, Side::Quote).is_some() {
                return None;
            }
            let toks = ctx.query_positions(field, opts, &text, true);
            if toks.is_empty() {
                return None;
            }
            let terms: Vec<String> = toks.into_iter().map(|(t, _)| t).collect();
            Some(Plan::All(field_key(Kind::Text, field), terms.into()))
        }
        "multi_match" => {
            let bm = bm?;
            if !keys_subset(bm, &["query", "fields", "type", "operator", "minimum_should_match", "boost", "tie_breaker", "_name"]) {
                return None;
            }
            let typ = bm.get("type").and_then(|t| t.as_str()).unwrap_or("best_fields");
            if typ != "best_fields" && typ != "most_fields" {
                return None;
            }
            let query = bm.get("query").and_then(value_to_string).unwrap_or_default();
            if query.is_empty() {
                return None;
            }
            let fields: Vec<String> = match bm.get("fields") {
                Some(Value::Array(a)) => a.iter().filter_map(value_to_string).collect(),
                Some(Value::String(s)) => vec![s.clone()],
                _ => return None,
            };
            if fields.is_empty() {
                return None;
            }
            let mut raw = Map::new();
            raw.insert("query".to_string(), Value::String(query));
            for k in ["operator", "minimum_should_match"] {
                if let Some(v) = bm.get(k) {
                    raw.insert(k.to_string(), v.clone());
                }
            }
            let raw = Value::Object(raw);
            let mut parts = Vec::new();
            for f in &fields {
                let name = match f.find('^') {
                    Some(i) => &f[..i],
                    None => f.as_str(),
                };
                parts.push(plan_match(ctx, name, &raw)?);
            }
            Some(Plan::Or(parts))
        }
        "term" => {
            let bm = bm?;
            if bm.len() != 1 {
                return None;
            }
            let (field, raw) = single(bm)?;
            if !plain_field(idx, field) {
                return None;
            }
            let mut val = raw;
            if let Some(m) = raw.as_object() {
                if !keys_subset(m, &["value", "boost", "_name"]) {
                    return None;
                }
                val = m.get("value")?;
            }
            let nval = crate::mapping::fields::normalize_query_value(idx, field, val);
            let ftype = ftype_of(idx, field);
            match ftype.as_str() {
                "keyword" => match value_scalar_string(&nval) {
                    Some(t) => Some(Plan::Any(field_key(Kind::Exact, field), Arc::from([t]))),
                    None => Some(Plan::Empty),
                },
                "text" => {
                    let t = value_scalar_string(&nval)?;
                    Some(Plan::Any(field_key(Kind::Text, field), Arc::from([t])))
                }
                "integer" | "long" | "short" | "byte" => {
                    let v = to_f64(&nval)?;
                    if !v.is_finite() || (ftype == "long" && v.abs() >= (1u64 << 53) as f64) {
                        // At 2^53, a different stored long can round to the same f64.
                        return None;
                    }
                    Some(Plan::ExactRange(field_key(Kind::Numeric, field), v, v))
                }
                "float" | "double" | "half_float" | "scaled_float" => {
                    let def = mapping_field_def(idx, field)?;
                    let parsed = crate::search::eval::parse_term_value(&ftype, def, &nval).ok()?;
                    let v = parsed.first()?.as_f64()?;
                    let key = field_key(Kind::Numeric, field);
                    if v == 0.0 && ftype != "scaled_float" {
                        // The range returns both signs. The evaluator checks the sign.
                        return Some(Plan::Range(key, v, v));
                    }
                    Some(Plan::ExactRange(key, v, v))
                }
                _ => None,
            }
        }
        "terms" => {
            let bm = bm?;
            let mut field = None;
            for k in bm.keys() {
                if k != "boost" && k != "_name" {
                    field = Some(k);
                    break;
                }
            }
            let field = field?;
            if bm.keys().any(|k| k != field && k != "boost" && k != "_name") {
                return None;
            }
            if !plain_field(idx, field) || ftype_of(idx, field) != "keyword" {
                return None;
            }
            if crate::settings::find_setting(&idx.settings, "max_terms_count").is_some() {
                return None;
            }
            let list = bm.get(field)?.as_array()?;
            let normalized = mapping_field_def(idx, field)
                .and_then(|d| d.get("normalizer"))
                .and_then(|n| n.as_str())
                .is_some_and(|n| !n.is_empty());
            let mut terms = Vec::with_capacity(list.len());
            for item in list {
                if item.is_object() {
                    return None;
                }
                let t = if normalized {
                    value_scalar_string(&crate::mapping::fields::normalize_query_value(idx, field, item))
                } else {
                    value_scalar_string(item)
                };
                terms.push(t.unwrap_or_default());
            }
            Some(Plan::Any(field_key(Kind::Exact, field), terms.into()))
        }
        "prefix" => {
            let bm = bm?;
            if bm.len() != 1 {
                return None;
            }
            let (field, raw) = single(bm)?;
            if !plain_field(idx, field) || ftype_of(idx, field) != "keyword" {
                return None;
            }
            let mut val = raw;
            if let Some(m) = raw.as_object() {
                if !keys_subset(m, &["value", "boost", "_name", "rewrite"]) {
                    return None;
                }
                val = m.get("value")?;
            }
            let nval = crate::mapping::fields::normalize_query_value(idx, field, val);
            match value_scalar_string(&nval) {
                Some(p) => Some(Plan::Prefix(field_key(Kind::Exact, field), p)),
                None => Some(Plan::Empty),
            }
        }
        "exists" => {
            let bm = bm?;
            if !keys_subset(bm, &["field", "boost", "_name"]) {
                return None;
            }
            let field = bm.get("field").and_then(value_to_string)?;
            if !plain_field(idx, &field) || idx.mappings.get("derived").is_some() {
                return None;
            }
            let def = mapping_field_def(idx, &field)?;
            if def.get("type").and_then(|t| t.as_str()) != Some("keyword") {
                return None;
            }
            if def.contains_key("fields") || def.contains_key("properties") || def.contains_key("index") || def.contains_key("doc_values") {
                return None;
            }
            Some(Plan::Exists(field_key(Kind::Exact, &field)))
        }
        "range" => {
            let bm = bm?;
            if bm.len() != 1 {
                return None;
            }
            let (field, cond) = single(bm)?;
            plan_range(ctx, field, cond.as_object()?)
        }
        "geo_distance" => plan_geo_distance(ctx, bm?),
        "geo_bounding_box" => plan_geo_box(ctx, bm?),
        "ids" => {
            let bm = bm?;
            let list: Vec<String> = match bm.get("values")? {
                Value::Array(a) => a.iter().map(|v| value_scalar_string(v).unwrap_or_default()).collect(),
                _ => return None,
            };
            Some(Plan::Ids(list))
        }
        "bool" => {
            let bm = bm?;
            if !keys_subset(bm, &["must", "should", "filter", "must_not", "minimum_should_match", "boost", "adjust_pure_negative", "_name"]) {
                return None;
            }
            let mut and = Vec::new();
            for k in ["must", "filter"] {
                for c in query_list(bm.get(k)) {
                    if let Some(p) = c.as_object().and_then(|m| plan(ctx, m)) {
                        and.push(p);
                    }
                }
            }
            let should = query_list(bm.get("should"));
            let has_positives = bm.get("must").is_some_and(|v| !query_list(Some(v)).is_empty())
                || bm.get("filter").is_some_and(|v| !query_list(Some(v)).is_empty());
            let msm = match bm.get("minimum_should_match") {
                Some(spec) => minimum_should_match(spec, should.len(), 0),
                None if !has_positives => 1,
                None => 0,
            };
            if !should.is_empty() && msm >= 1 {
                let mut or = Vec::new();
                let mut all = true;
                for c in should {
                    match c.as_object().and_then(|m| plan(ctx, m)) {
                        Some(p) => or.push(p),
                        None => {
                            all = false;
                            break;
                        }
                    }
                }
                if all {
                    and.push(Plan::Or(or));
                }
            }
            if and.is_empty() {
                return None;
            }
            Some(Plan::And(and))
        }
        "constant_score" => plan(ctx, bm?.get("filter")?.as_object()?),
        // the scores come from functions of each document; the matches are the inner query's
        // (min_score only removes documents)
        "function_score" => match bm?.get("query") {
            Some(q) => plan(ctx, q.as_object()?),
            None => Some(Plan::AllDocs),
        },
        "script_score" => plan(ctx, bm?.get("query")?.as_object()?),
        "boosting" => plan(ctx, bm?.get("positive")?.as_object()?),
        "dis_max" => {
            let qs = bm?.get("queries")?.as_array()?;
            if qs.is_empty() {
                return None;
            }
            let mut or = Vec::new();
            for c in qs {
                or.push(plan(ctx, c.as_object()?)?);
            }
            Some(Plan::Or(or))
        }
        _ => None,
    }
}

// ------------------------------------------------------------- execution

fn union(a: Vec<u32>, b: &[u32]) -> Vec<u32> {
    let mut out = Vec::with_capacity(a.len() + b.len());
    let (mut i, mut j) = (0, 0);
    while i < a.len() && j < b.len() {
        if a[i] < b[j] {
            out.push(a[i]);
            i += 1;
        } else if a[i] > b[j] {
            out.push(b[j]);
            j += 1;
        } else {
            out.push(a[i]);
            i += 1;
            j += 1;
        }
    }
    out.extend_from_slice(&a[i..]);
    out.extend_from_slice(&b[j..]);
    out
}

/// Keep the intersection in the shorter sorted list's existing allocation.
fn intersect<T>(short: &mut Vec<u32>, mut long: &[T], doc_num: impl Fn(&T) -> u32) {
    if short.len() <= long.len() / 16 {
        // A short list can skip long stretches of postings by seeking forward.
        short.retain(|&doc| {
            let skip = long.partition_point(|entry| doc_num(entry) < doc);
            long = &long[skip..];
            long.first().is_some_and(|entry| doc_num(entry) == doc)
        });
        return;
    }
    short.retain(|&doc| {
        while let Some((entry, rest)) = long.split_first() {
            let next = doc_num(entry);
            if next >= doc {
                return next == doc;
            }
            long = rest;
        }
        false
    });
}

fn live_docs(inv: &InvertedIndex, p: &[(u32, u32)]) -> Vec<u32> {
    p.iter().map(|e| e.0).filter(|d| inv.live(*d)).collect()
}

fn numeric_range(nums: &[(f64, u32)], lo: f64, hi: f64) -> &[(f64, u32)] {
    let start = nums.partition_point(|&(v, _)| v < lo);
    let end = nums.partition_point(|&(v, _)| v <= hi);
    &nums[start..end.max(start)]
}

fn visit_set_bits(bits: &[u64], mut visit: impl FnMut(usize)) {
    for (word, mut bits) in bits.iter().copied().enumerate() {
        while bits != 0 {
            let pos = word * 64 + bits.trailing_zeros() as usize;
            bits &= bits - 1;
            visit(pos);
        }
    }
}

fn range_docs(inv: &InvertedIndex, entries: &[(f64, u32)]) -> Vec<u32> {
    let mut out = Vec::with_capacity(entries.len().min(inv.live_count()));
    let word_count = inv.ids.len().div_ceil(64);
    if entries.len() <= word_count {
        out.extend(entries.iter().map(|&(_, doc)| doc).filter(|&doc| inv.live(doc)));
        out.sort_unstable();
        out.dedup();
        return out;
    }

    // A wide range can touch the same document many times. Enumerate set bits
    // in document order to deduplicate the matches and feed sorted set operations.
    let mut matches = vec![0u64; word_count];
    for &(_, doc) in entries {
        matches[doc as usize / 64] |= 1 << (doc % 64);
    }
    visit_set_bits(&matches, |doc| {
        let doc = doc as u32;
        if inv.live(doc) {
            out.push(doc);
        }
    });
    out
}

enum Conjunct<'a> {
    Docs(Vec<u32>),
    Postings(&'a [(u32, u32)]),
    Range { column: &'a FieldIndex, lo: f64, hi: f64, entries: &'a [(f64, u32)] },
}

impl Conjunct<'_> {
    fn len(&self) -> usize {
        match self {
            Self::Docs(docs) => docs.len(),
            Self::Postings(postings) => postings.len(),
            Self::Range { entries, .. } => entries.len(),
        }
    }
}

/// Start from the shortest input. A range can clear the marks of the surviving
/// candidates in value order without materializing and sorting its matches.
fn run_and(inv: &InvertedIndex, plans: &[Plan]) -> Vec<u32> {
    let mut inputs = Vec::with_capacity(plans.len());
    for plan in plans {
        let input = match plan {
            Plan::AllDocs => continue,
            Plan::Any(key, terms) if terms.len() == 1 => {
                let Some(postings) = inv.fields[key].postings.get(&terms[0]) else { return Vec::new() };
                Conjunct::Postings(postings)
            }
            Plan::Range(key, lo, hi) | Plan::ExactRange(key, lo, hi) => {
                let column = &inv.fields[key];
                Conjunct::Range { column, lo: *lo, hi: *hi, entries: numeric_range(&column.nums, *lo, *hi) }
            }
            _ => Conjunct::Docs(run(inv, plan)),
        };
        if input.len() == 0 {
            return Vec::new();
        }
        inputs.push(input);
    }
    inputs.sort_unstable_by_key(Conjunct::len);
    let mut inputs = inputs.into_iter();
    let mut out = match inputs.next() {
        Some(Conjunct::Docs(docs)) => docs,
        Some(Conjunct::Postings(postings)) => live_docs(inv, postings),
        Some(Conjunct::Range { entries, .. }) => range_docs(inv, entries),
        None if plans.is_empty() => return Vec::new(),
        None => return run(inv, &Plan::AllDocs),
    };
    let mut misses = Vec::new();
    for input in inputs {
        if out.is_empty() {
            break;
        }
        match input {
            Conjunct::Docs(docs) => intersect(&mut out, &docs, |&doc| doc),
            Conjunct::Postings(postings) => intersect(&mut out, postings, |&(doc, _)| doc),
            Conjunct::Range { column, lo, hi, entries } => {
                if entries.len() / 4 >= out.len()
                    && (column.single_numbers.get().is_some() || entries.len() >= column.nums.len() / 16)
                    && out.iter().all(|&doc| column.len_of(doc) <= 1)
                {
                    let values = column.single_numbers();
                    out.retain(|&doc| values.get(doc as usize).is_some_and(|&value| lo <= value && value <= hi));
                    continue;
                }
                misses.resize(inv.ids.len().div_ceil(64), 0u64);
                misses.fill(0);
                for &doc in &out {
                    misses[doc as usize / 64] |= 1 << (doc % 64);
                }
                for &(_, doc) in entries {
                    misses[doc as usize / 64] &= !(1 << (doc % 64));
                }
                out.retain(|&doc| misses[doc as usize / 64] & (1 << (doc % 64)) == 0);
            }
        }
    }
    out
}

fn visit_geo_box_docs(
    inv: &InvertedIndex,
    lat: &str,
    lon: &str,
    [south, north, west, east]: [f64; 4],
    mut visit: impl FnMut(u32),
) {
    let latitudes = numeric_range(&inv.fields[lat].nums, south, north);
    let longitudes = &inv.fields[lon].nums;
    let (west_values, east_values) = if west <= east {
        (numeric_range(longitudes, west, east), &longitudes[..0])
    } else {
        (numeric_range(longitudes, west, 180.0), numeric_range(longitudes, -180.0, east))
    };
    let lon_count = west_values.len() + east_values.len();
    if latitudes.is_empty() || lon_count == 0 {
        return;
    }

    let latitudes_iter = latitudes.iter().chain(&[]);
    let longitudes_iter = west_values.iter().chain(east_values);
    let (smaller, larger) = if latitudes.len() <= lon_count {
        (latitudes_iter, longitudes_iter)
    } else {
        (longitudes_iter, latitudes_iter)
    };
    let mut in_smaller = vec![false; inv.ids.len()];
    for &(_, doc) in smaller {
        if inv.live(doc) {
            in_smaller[doc as usize] = true;
        }
    }
    for &(_, doc) in larger {
        if in_smaller[doc as usize] {
            in_smaller[doc as usize] = false;
            visit(doc);
        }
    }
}

/// Live doc numbers of a plan, ascending.
fn run(inv: &InvertedIndex, p: &Plan) -> Vec<u32> {
    match p {
        Plan::Empty => Vec::new(),
        Plan::AllDocs => (0..inv.ids.len() as u32).filter(|d| inv.live(*d)).collect(),
        Plan::Any(k, terms) => {
            let f = &inv.fields[k];
            if terms.len() > 2 {
                // many terms (a large `terms` query): one sort instead of a
                // merge per term
                let mut out: Vec<u32> = Vec::new();
                for t in terms.iter() {
                    if let Some(ps) = f.postings.get(t) {
                        out.extend(ps.iter().map(|e| e.0).filter(|d| inv.live(*d)));
                    }
                }
                out.sort_unstable();
                out.dedup();
                return out;
            }
            let mut out = Vec::new();
            for t in terms.iter() {
                if let Some(ps) = f.postings.get(t) {
                    out = union(out, &live_docs(inv, ps));
                }
            }
            out
        }
        Plan::All(k, terms) => {
            let f = &inv.fields[k];
            let mut lists: Vec<&Vec<(u32, u32)>> = Vec::new();
            for t in terms.iter() {
                match f.postings.get(t) {
                    Some(ps) => lists.push(ps),
                    None => return Vec::new(),
                }
            }
            lists.sort_unstable_by_key(|l| l.len());
            let Some((first, rest)) = lists.split_first() else { return Vec::new() };
            let mut out = live_docs(inv, first);
            for postings in rest {
                intersect(&mut out, postings, |&(doc, _)| doc);
            }
            out
        }
        Plan::Prefix(k, prefix) => {
            let f = &inv.fields[k];
            let mut out: Vec<u32> = Vec::new();
            for (t, ps) in &f.postings {
                if t.starts_with(prefix.as_str()) {
                    out.extend(ps.iter().map(|e| e.0).filter(|d| inv.live(*d)));
                }
            }
            out.sort_unstable();
            out.dedup();
            out
        }
        Plan::Exists(k) => {
            let f = &inv.fields[k];
            (0..f.lens.len() as u32).filter(|d| f.lens[*d as usize] > 0 && inv.live(*d)).collect()
        }
        Plan::Range(k, lo, hi) | Plan::ExactRange(k, lo, hi) => {
            range_docs(inv, numeric_range(&inv.fields[k].nums, *lo, *hi))
        }
        Plan::GeoBox(lat, lon, bounds) => {
            let mut out = Vec::new();
            visit_geo_box_docs(inv, lat, lon, *bounds, |doc| out.push(doc));
            out.sort_unstable();
            out
        }
        Plan::Ids(ids) => {
            let mut out: Vec<u32> = ids.iter().filter_map(|id| inv.doc_of(id)).collect();
            out.sort_unstable();
            out.dedup();
            out
        }
        Plan::And(ps) => run_and(inv, ps),
        Plan::Or(ps) => {
            let mut out = Vec::new();
            for p in ps {
                out = union(out, &run(inv, p));
            }
            out
        }
    }
}

/// The documents a search has to evaluate, as positions in the index order.
pub struct Candidates {
    /// Positions in `Index::order`, ascending.
    pub positions: Vec<usize>,
    /// For a top-level `match`: the evaluator's result for each position,
    /// computed from the postings (the same BM25 arithmetic).
    pub results: Option<Vec<(bool, f64)>>,
    /// Whether an id occurs more than once in the index order.
    pub dup_ids: bool,
    /// The doc number of each position.
    pub docs: Vec<u32>,
    /// The index content version the doc numbers belong to.
    pub version: u64,
}

impl Candidates {
    /// The index into `positions` of order position `i`, when it is a candidate.
    pub fn find(&self, i: usize) -> Option<usize> {
        self.positions.binary_search(&i).ok()
    }
}

const NO_DOC: u32 = u32::MAX;

/// Doc number per position of the index order (NO_DOC: not indexed), cached
/// per index content.
fn order_docs(idx: &Index, inv: &InvertedIndex) -> Arc<OrderMap> {
    let last = idx.order.last().and_then(|id| inv.doc_of(id));
    {
        let c = inv.order_map.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(m) = c.as_ref() {
            if m.version == inv.version && m.docs.len() == idx.order.len() && m.last == last {
                return Arc::clone(m);
            }
        }
    }
    let mut seen = vec![false; inv.ids.len()];
    let mut dups = false;
    let docs: Vec<u32> = idx
        .order
        .iter()
        .map(|id| match inv.doc_of(id) {
            Some(d) => {
                dups |= std::mem::replace(&mut seen[d as usize], true);
                d
            }
            None => NO_DOC,
        })
        .collect();
    let order = Arc::new(OrderMap { version: inv.version, last, docs, dups, positions: Default::default() });
    *inv.order_map.lock().unwrap_or_else(|e| e.into_inner()) = Some(Arc::clone(&order));
    order
}

/// Project candidates into index order without scanning the full order map.
fn candidate_docs_by_position(
    inv: &InvertedIndex, order: &OrderMap, docs: impl ExactSizeIterator<Item = u32>,
) -> Option<(Vec<usize>, Vec<u32>)> {
    let count = docs.len();
    if count == 0 {
        return Some((Vec::new(), Vec::new()));
    }
    if order.dups || order.docs.len() > u32::MAX as usize || count > order.docs.len() / 4 {
        return None;
    }
    let positions = order.positions.get_or_init(|| {
        let mut positions = vec![u32::MAX; inv.ids.len()];
        for (pos, &doc) in order.docs.iter().enumerate() {
            if doc != NO_DOC {
                positions[doc as usize] = pos as u32;
            }
        }
        positions
    });
    let selected = docs.map(|doc| positions[doc as usize]).filter(|&pos| pos != u32::MAX);
    let word_count = order.docs.len().div_ceil(64);
    if count <= word_count / 2 {
        let mut sorted = Vec::with_capacity(count);
        sorted.extend(selected);
        sorted.sort_unstable();
        return Some(sorted.into_iter().map(|pos| (pos as usize, order.docs[pos as usize])).unzip());
    }

    // For larger sets, enumerate a packed bitmap already in tie order.
    let mut bits = vec![0u64; word_count];
    for pos in selected {
        bits[pos as usize / 64] |= 1 << (pos % 64);
    }
    let mut ordered_positions = Vec::with_capacity(count);
    let mut ordered_docs = Vec::with_capacity(count);
    visit_set_bits(&bits, |pos| {
        ordered_positions.push(pos);
        ordered_docs.push(order.docs[pos]);
    });
    Some((ordered_positions, ordered_docs))
}

fn candidate_docs(inv: &InvertedIndex, plan: &Plan, order: &OrderMap) -> (Vec<usize>, Vec<u32>) {
    let bits = match plan {
        Plan::AllDocs => None,
        Plan::Any(key, terms) => {
            let postings = &inv.fields[key].postings;
            if let [term] = terms.as_ref() {
                let entries = postings.get(term).map_or(&[][..], Vec::as_slice);
                if let Some(candidates) = candidate_docs_by_position(inv, order, entries.iter().map(|&(doc, _)| doc)) {
                    return candidates;
                }
            }
            // Visit postings directly for membership, without sorting or
            // deduplicating their document numbers.
            let mut bits = vec![false; inv.ids.len()];
            let entries = terms.iter().filter_map(|term| postings.get(term)).flatten();
            for &(doc, _) in entries {
                if inv.live(doc) {
                    bits[doc as usize] = true;
                }
            }
            Some(bits)
        }
        Plan::Range(key, lo, hi) | Plan::ExactRange(key, lo, hi) => {
            let mut bits = vec![false; inv.ids.len()];
            for &(_, doc) in numeric_range(&inv.fields[key].nums, *lo, *hi) {
                if inv.live(doc) {
                    bits[doc as usize] = true;
                }
            }
            Some(bits)
        }
        Plan::GeoBox(lat, lon, bounds) => {
            let mut bits = vec![false; inv.ids.len()];
            visit_geo_box_docs(inv, lat, lon, *bounds, |doc| bits[doc as usize] = true);
            Some(bits)
        }
        _ => {
            let docs = run(inv, plan);
            if let Some(candidates) = candidate_docs_by_position(inv, order, docs.iter().copied()) {
                return candidates;
            }
            let mut bits = vec![false; inv.ids.len()];
            for doc in docs {
                bits[doc as usize] = true;
            }
            Some(bits)
        }
    };
    order.docs.iter().copied().enumerate()
        .filter(|&(_, doc)| doc != NO_DOC && bits.as_ref().is_none_or(|b| b[doc as usize]))
        .unzip()
}

/// A top-level `match` the postings answer exactly (see [`match_results`]).
struct DirectMatch {
    key: String,
    def: Map<String, Value>,
    qtokens: Arc<[String]>,
    required: usize,
    boost: f64,
}

impl DirectMatch {
    fn membership_is_exact(&self, plan: &Plan) -> bool {
        match plan {
            Plan::Any(..) => self.required == 1,
            Plan::All(..) => self.required == self.qtokens.len(),
            _ => false,
        }
    }
}

/// The direct form of a top-level `match` query: the evaluator would score
/// every document from the index statistics (`QueryCtx::eval_match` reaches
/// `score_match` for every indexed document under the conditions of
/// `plan_match`), so the result of each document follows from the postings.
fn direct_match(ctx: &QueryCtx, q: &Map<String, Value>, p: &Plan) -> Option<DirectMatch> {
    let (kind, body) = single(q)?;
    if kind != "match" {
        return None;
    }
    let (key, qtokens) = match p {
        // text postings only (a keyword `match` is a term lookup)
        Plan::Any(k, t) | Plan::All(k, t) if parse_key(k).0 == Kind::Text => (k.clone(), t.clone()),
        _ => return None,
    };
    let (field, raw) = single(body.as_object()?)?;
    let (_, opts) = crate::search::eval::query_text(raw);
    let mut boost = 1.0;
    if let Some(b) = opts.and_then(|m| m.get("boost")).and_then(to_f64) {
        boost *= b;
    }
    let operator = opts.and_then(|m| m.get("operator")).and_then(|o| o.as_str()).unwrap_or("or").to_lowercase();
    let mut required = 1usize;
    if qtokens.len() > 1 {
        if let Some(spec) = opts.and_then(|m| m.get("minimum_should_match")) {
            required = minimum_should_match_checked(spec, qtokens.len()).ok()?;
        } else if operator == "and" {
            required = qtokens.len();
        }
    }
    if required == 0 {
        return None;
    }
    let def = mapping_field_def(ctx.idx, field)?.clone();
    Some(DirectMatch { key, def, qtokens, required, boost })
}

struct PreparedMatch<'a> {
    field: &'a FieldIndex,
    lists: Vec<Option<&'a Vec<(u32, u32)>>>,
    idfs: Vec<f64>,
    scorer: MatchScorer,
}

fn prepare_match<'a>(inv: &'a InvertedIndex, dm: &DirectMatch) -> PreparedMatch<'a> {
    let f = &inv.fields[&dm.key];
    let lists: Vec<Option<&Vec<(u32, u32)>>> = dm.qtokens.iter().map(|t| f.postings.get(t)).collect();
    let idfs = dm.qtokens.iter().zip(&lists)
        .map(|(term, list)| {
            let df = list.map_or(0, |postings| cached_df(inv, &dm.key, term, postings));
            match_idf(f.docs_with, df)
        })
        .collect();
    let scorer = MatchScorer::new(&dm.def, "text", dm.required, dm.boost, f.docs_with, f.sum_len as usize);
    PreparedMatch { field: f, lists, idfs, scorer }
}

impl PreparedMatch<'_> {
    fn score_doc(&self, doc: u32) -> (bool, f64) {
        let frequencies = self.lists.iter().map(|list| tf_of(*list, doc) as usize);
        self.scorer.score(self.field.len_of(doc) as usize, frequencies, |i| self.idfs[i])
    }

    fn scores<'a>(&'a self, docs: impl Iterator<Item = u32> + 'a) -> impl Iterator<Item = (bool, f64)> + 'a {
        // Reuse the position in each posting list when document numbers
        // advance, and seek again when index order moves backwards.
        let mut at = vec![0usize; self.lists.len()];
        docs.map(move |doc| {
            let frequencies = self.lists.iter().zip(&mut at).map(|(list, cursor)| {
                match list {
                    Some(p) => {
                        let mut i = *cursor;
                        if i >= p.len() || p[i].0 > doc {
                            i = p.partition_point(|e| e.0 < doc);
                        } else {
                            while i < p.len() && p[i].0 < doc {
                                i += 1;
                            }
                        }
                        *cursor = i;
                        if i < p.len() && p[i].0 == doc {
                            p[i].1 as usize
                        } else {
                            0
                        }
                    }
                    None => 0,
                }
            });
            self.scorer.score(self.field.len_of(doc) as usize, frequencies, |i| self.idfs[i])
        })
    }
}

/// [`DirectMatch`] results of the documents `docs`.
fn match_results(inv: &InvertedIndex, dm: &DirectMatch, docs: impl Iterator<Item = u32>) -> Vec<(bool, f64)> {
    prepare_match(inv, dm).scores(docs).collect()
}

fn frequent_match_candidates(idx: &Index, inv: &InvertedIndex, dm: &DirectMatch) -> Option<Candidates> {
    match dm.qtokens.as_ref() {
        [term] => dense_match_candidates(idx, inv, dm, [term]),
        [first, second] => dense_match_candidates(idx, inv, dm, [first, second]),
        _ => None,
    }
}

/// Collect a small number of dense posting lists into one frequency row per
/// document. In index order, the same lookup selects and scores each candidate.
#[inline(never)]
fn dense_match_candidates<const N: usize>(
    idx: &Index, inv: &InvertedIndex, dm: &DirectMatch, terms: [&String; N],
) -> Option<Candidates> {
    let field = &inv.fields[&dm.key];
    let lists = terms.map(|term| field.postings.get(term));
    // The table costs a word per term and document, including dead numbers.
    if lists.iter().any(|p| p.is_none_or(|list| list.len() <= inv.ids.len() / 8)) {
        return None;
    }
    let required = dm.required.min(N);
    let order = order_docs(idx, inv);
    let mut capacity = if required > 1 { order.docs.len() } else { 0 };
    let mut frequencies = vec![[0u32; N]; inv.ids.len()];
    let mut idfs = [0.0; N];
    for (i, (term, postings)) in terms.into_iter().zip(lists).enumerate() {
        let postings = postings?;
        for &(doc, freq) in postings {
            frequencies[doc as usize][i] = freq;
        }
        let df = cached_df(inv, &dm.key, term, postings);
        idfs[i] = match_idf(field.docs_with, df);
        capacity = if required > 1 { capacity.min(df) } else { capacity.saturating_add(df) };
    }
    let capacity = capacity.min(order.docs.len());
    let scorer = MatchScorer::new(&dm.def, "text", dm.required, dm.boost, field.docs_with, field.sum_len as usize);
    let mut positions = Vec::with_capacity(capacity);
    let mut docs = Vec::with_capacity(capacity);
    let mut results = Vec::with_capacity(capacity);
    for (pos, &doc) in order.docs.iter().enumerate() {
        if doc == NO_DOC {
            continue;
        }
        let freqs = frequencies[doc as usize];
        if freqs.iter().filter(|&&freq| freq != 0).count() >= required {
            positions.push(pos);
            docs.push(doc);
            results.push(scorer.score(field.len_of(doc) as usize, freqs.into_iter().map(|freq| freq as usize), |i| idfs[i]));
        }
    }
    Some(Candidates { positions, results: Some(results), dup_ids: order.dups, docs, version: inv.version })
}

/// A top-level `range` on a numeric or date field: decided per candidate
/// from its doc values with the evaluator's own comparison
/// (`QueryCtx::range_on_values`), without the per-document query dispatch.
struct DirectRange {
    field: String,
    cond: Map<String, Value>,
    candidate_boost: Option<f64>,
}

fn direct_range(q: &Map<String, Value>, p: &Plan) -> Option<DirectRange> {
    let (kind, body) = single(q)?;
    if kind != "range" || !matches!(p, Plan::Range(..) | Plan::ExactRange(..)) {
        return None;
    }
    let (field, cond) = single(body.as_object()?)?;
    let cond = cond.as_object()?;
    let candidate_boost = matches!(p, Plan::ExactRange(..))
        .then(|| cond.get("boost").and_then(to_f64).unwrap_or(1.0));
    Some(DirectRange { field: field.clone(), cond: cond.clone(), candidate_boost })
}

/// A query the index answers per document exactly as the evaluator would
/// (`QueryCtx::eval`): a `match`, a keyword/text `term`, a numeric/date
/// `range`, or a `bool` of these (`eval_bool`'s arithmetic replayed on the
/// clause results).
enum Direct {
    Match(DirectMatch),
    MultiMatch {
        clauses: Vec<DirectMatch>,
        most_fields: bool,
        tie_breaker: f64,
        boost: f64,
    },
    Range(DirectRange),
    GeoDistance(GeoDistanceQuery),
    /// Matches the documents with the term (constant score `boost`).
    Term { key: String, term: String, boost: f64 },
    /// Matches the documents with any of the terms (constant score `boost`).
    Terms { key: String, terms: Arc<[String]>, boost: f64 },
    Exists { key: String, boost: f64 },
    /// Every document (constant score `boost`).
    All { boost: f64 },
    Bool(Box<DirectBool>),
    ConstantScore { filter: Box<Direct>, boost: f64 },
    /// `function_score` / `script_score` (`kind`) over a direct inner query: the functions
    /// run per document on the inner result.
    Scored {
        kind: &'static str,
        body: Map<String, Value>,
        inner: Box<Direct>,
        plan: Option<crate::search::eval_extra::FsPlan>,
    },
}

struct DirectBool {
    must: Vec<Direct>,
    filter: Vec<Direct>,
    should: Vec<Direct>,
    must_not: Vec<Direct>,
    msm: Option<Value>,
    boost: f64,
    adjust: bool,
}

impl Direct {
    fn keys(&self, idx: &Index, out: &mut Vec<String>) {
        let mut add = |k: String| {
            if !out.contains(&k) {
                out.push(k);
            }
        };
        match self {
            Direct::Match(m) => add(m.key.clone()),
            Direct::MultiMatch { clauses, .. } => {
                for m in clauses {
                    add(m.key.clone());
                }
            }
            Direct::Range(r) => add(field_key(Kind::Numeric, &r.field)),
            Direct::GeoDistance(query) => add(field_key(Kind::GeoDistance, &query.field)),
            Direct::Term { key, .. } | Direct::Terms { key, .. } | Direct::Exists { key, .. } => {
                add(key.clone());
            }
            Direct::All { .. } => {}
            Direct::ConstantScore { filter, .. } => filter.keys(idx, out),
            Direct::Scored { inner, plan, .. } => {
                if let Some(plan) = plan {
                    for key in plan.column_fields().filter_map(|field| score_field_key(idx, field)) {
                        add(key);
                    }
                }
                inner.keys(idx, out);
            }
            Direct::Bool(b) => {
                for d in b.must.iter().chain(&b.filter).chain(&b.should).chain(&b.must_not) {
                    d.keys(idx, out);
                }
            }
        }
    }

    /// A score that can be assigned without further checks once the
    /// top-level candidate plan has established membership.
    fn candidate_score(&self) -> Option<f64> {
        match self {
            Self::All { boost } | Self::Term { boost, .. } | Self::Terms { boost, .. }
            | Self::Exists { boost, .. } => Some(*boost),
            Self::Range(range) => range.candidate_boost,
            Self::ConstantScore { filter, boost } => filter.candidate_score().map(|_| *boost),
            _ => None,
        }
    }
}

fn direct_query(ctx: &QueryCtx, q: &Map<String, Value>) -> Option<Direct> {
    let p = plan(ctx, q)?;
    let (kind, body) = single(q)?;
    match kind.as_str() {
        "match" => match direct_match(ctx, q, &p) {
            Some(dm) => Some(Direct::Match(dm)),
            None => {
                // a keyword field: membership of the one normalized term
                let (key, terms) = match p {
                    Plan::Any(k, t) if t.len() == 1 && k.starts_with('k') => (k, t),
                    _ => return None,
                };
                let (_, raw) = single(body.as_object()?)?;
                let (_, opts) = crate::search::eval::query_text(raw);
                let boost = opts.and_then(|m| m.get("boost")).and_then(to_f64).unwrap_or(1.0);
                Some(Direct::Term { key, term: terms.first()?.clone(), boost })
            }
        },
        "match_all" => {
            let boost = body.as_object()?.get("boost").and_then(to_f64).unwrap_or(1.0);
            Some(Direct::All { boost })
        }
        "terms" => {
            let (key, terms) = match p {
                Plan::Any(k, t) => (k, t),
                _ => return None,
            };
            let boost = body.as_object()?.get("boost").and_then(to_f64).unwrap_or(1.0);
            Some(Direct::Terms { key, terms, boost })
        }
        "exists" => {
            let Plan::Exists(key) = p else { return None };
            let boost = body.as_object()?.get("boost").and_then(to_f64).unwrap_or(1.0);
            Some(Direct::Exists { key, boost })
        }
        "constant_score" => {
            let body = body.as_object()?;
            if !keys_subset(body, &["filter", "boost", "_name"]) {
                return None;
            }
            let filter = direct_query(ctx, body.get("filter")?.as_object()?)?;
            let boost = body.get("boost").and_then(to_f64).unwrap_or(1.0);
            Some(Direct::ConstantScore { filter: Box::new(filter), boost })
        }
        "range" => direct_range(q, &p).map(Direct::Range),
        "geo_distance" => GeoDistanceQuery::parse(ctx.idx, body).ok().flatten().map(Direct::GeoDistance),
        "function_score" | "script_score" => {
            let bm = body.as_object()?;
            let inner = match bm.get("query") {
                Some(q) => direct_query(ctx, q.as_object()?)?,
                None if kind == "function_score" => Direct::All { boost: 1.0 },
                None => return None,
            };
            let kind = if kind == "function_score" { "function_score" } else { "script_score" };
            let plan = if kind == "function_score" { crate::search::eval_extra::fs_plan(ctx, bm) } else { None };
            Some(Direct::Scored { kind, body: bm.clone(), inner: Box::new(inner), plan })
        }
        "term" => {
            let (key, terms) = match p {
                Plan::Any(k, t) if t.len() == 1 => (k, t),
                _ => return None,
            };
            let (_, raw) = single(body.as_object()?)?;
            let boost = raw.as_object().and_then(|m| m.get("boost")).and_then(to_f64).unwrap_or(1.0);
            Some(Direct::Term { key, term: terms.first()?.clone(), boost })
        }
        "multi_match" => {
            let bm = body.as_object()?;
            if !keys_subset(
                bm,
                &[
                    "query",
                    "fields",
                    "type",
                    "operator",
                    "minimum_should_match",
                    "boost",
                    "tie_breaker",
                    "_name",
                ],
            ) {
                return None;
            }
            let typ = bm.get("type").and_then(|t| t.as_str()).unwrap_or("best_fields");
            if typ != "best_fields" && typ != "most_fields" {
                return None;
            }
            let most_fields = typ == "most_fields";
            let tie_breaker = bm.get("tie_breaker").and_then(to_f64).unwrap_or(0.0);
            let boost = bm.get("boost").and_then(to_f64).unwrap_or(1.0);
            let query = bm.get("query").and_then(value_to_string).unwrap_or_default();
            if query.is_empty() {
                return None;
            }
            let fields: Vec<String> = match bm.get("fields") {
                Some(Value::Array(a)) => a.iter().filter_map(value_to_string).collect(),
                Some(Value::String(s)) => vec![s.clone()],
                _ => return None,
            };
            if fields.is_empty() {
                return None;
            }
            let Plan::Or(part_plans) = p else {
                return None;
            };
            if part_plans.len() != fields.len() {
                return None;
            }
            let mut clauses = Vec::with_capacity(fields.len());
            for (f, pp) in fields.iter().zip(part_plans.iter()) {
                let (name, fboost) = match f.find('^') {
                    Some(i) => {
                        let b = f[i + 1..].parse::<f64>().ok()?;
                        (&f[..i], b)
                    }
                    None => (f.as_str(), 1.0),
                };
                let mut inner = Map::new();
                inner.insert("query".to_string(), Value::String(query.clone()));
                inner.insert("boost".to_string(), serde_json::json!(fboost));
                for k in ["operator", "minimum_should_match"] {
                    if let Some(v) = bm.get(k) {
                        inner.insert(k.to_string(), v.clone());
                    }
                }
                let mut mf = Map::new();
                mf.insert(name.to_string(), Value::Object(inner));
                let mut mq = Map::new();
                mq.insert("match".to_string(), Value::Object(mf));
                clauses.push(direct_match(ctx, &mq, pp)?);
            }
            Some(Direct::MultiMatch { clauses, most_fields, tie_breaker, boost })
        }
        "bool" => {
            let bm = body.as_object()?;
            let list = |k: &str| -> Option<Vec<Direct>> {
                query_list(bm.get(k)).iter().map(|c| c.as_object().and_then(|m| direct_query(ctx, m))).collect()
            };
            Some(Direct::Bool(Box::new(DirectBool {
                must: list("must")?,
                filter: list("filter")?,
                should: list("should")?,
                must_not: list("must_not")?,
                msm: bm.get("minimum_should_match").cloned(),
                boost: bm.get("boost").and_then(to_f64).unwrap_or(1.0),
                adjust: bm.get("adjust_pure_negative").and_then(|v| v.as_bool()).unwrap_or(true),
            })))
        }
        _ => None,
    }
}

/// [`Direct`] with what it reads from the index resolved (shared by threads).
enum Prepared<'a> {
    Match(PreparedMatch<'a>),
    MultiMatch {
        clauses: Vec<PreparedMatch<'a>>,
        most_fields: bool,
        tie_breaker: f64,
        boost: f64,
    },
    /// Index into the range preparations.
    Range { field: &'a str, prep: usize },
    GeoDistance { query: &'a GeoDistanceQuery, points: &'a [Option<(f64, f64)>] },
    Term { list: Option<&'a Vec<(u32, u32)>>, boost: f64 },
    Exists { field: &'a str, column: &'a FieldIndex, boost: f64 },
    ConstantScore { filter: Box<Prepared<'a>>, boost: f64 },
    /// Bit per doc number: has one of the terms.
    Terms { bits: Vec<u64>, boost: f64 },
    All { boost: f64 },
    Bool { b: &'a DirectBool, must: Vec<Prepared<'a>>, filter: Vec<Prepared<'a>>, should: Vec<Prepared<'a>>, must_not: Vec<Prepared<'a>> },
    Scored { score: PreparedScore<'a>, inner: Box<Prepared<'a>> },
}

enum PreparedScore<'a> {
    Function(crate::search::eval_extra::PreparedFsPlan<'a>),
    UnplannedFunction(&'a Map<String, Value>),
    Script { query: crate::search::script_ctx::ScriptScore<'a>, key: u64 },
}

fn prepare<'a>(
    ctx: &QueryCtx, inv: &'a InvertedIndex, d: &'a Direct, candidate_matched: bool,
    preps: &mut Vec<std::rc::Rc<crate::search::eval::RangePrep>>,
) -> Option<Prepared<'a>> {
    if candidate_matched {
        if let Some(boost) = d.candidate_score() {
            return Some(Prepared::All { boost });
        }
    }
    Some(match d {
        Direct::Match(dm) => Prepared::Match(prepare_match(inv, dm)),
        Direct::MultiMatch { clauses, most_fields, tie_breaker, boost } => {
            Prepared::MultiMatch {
                clauses: clauses.iter().map(|dm| prepare_match(inv, dm)).collect(),
                most_fields: *most_fields,
                tie_breaker: *tie_breaker,
                boost: *boost,
            }
        }
        Direct::Range(dr) => {
            let prep = ctx.range_prep(&dr.field, &dr.cond);
            if prep.ftype == "wildcard" || prep.bounds.is_err() {
                return None;
            }
            preps.push(prep);
            Prepared::Range { field: &dr.field, prep: preps.len() - 1 }
        }
        Direct::GeoDistance(query) => Prepared::GeoDistance {
            query,
            points: &inv.fields[&field_key(Kind::GeoDistance, &query.field)].geo_fwd,
        },
        Direct::Term { key, term, boost } => Prepared::Term { list: inv.fields[key].postings.get(term), boost: *boost },
        Direct::Exists { key, boost } => Prepared::Exists {
            field: parse_key(key).1, column: &inv.fields[key], boost: *boost,
        },
        Direct::ConstantScore { filter, boost } => Prepared::ConstantScore {
            filter: Box::new(prepare(ctx, inv, filter, candidate_matched, preps)?),
            boost: *boost,
        },
        Direct::Terms { key, terms, boost } => {
            let f = &inv.fields[key];
            let mut bits = vec![0u64; inv.ids.len().div_ceil(64)];
            for t in terms.iter() {
                if let Some(ps) = f.postings.get(t) {
                    for &(d, _) in ps {
                        bits[d as usize / 64] |= 1 << (d % 64);
                    }
                }
            }
            Prepared::Terms { bits, boost: *boost }
        }
        Direct::All { boost } => Prepared::All { boost: *boost },
        Direct::Scored { kind, body, inner, plan } => {
            let inner = Box::new(prepare(ctx, inv, inner, candidate_matched, preps)?);
            let score = if let Some(plan) = plan {
                PreparedScore::Function(plan.prepare(|field| match field {
                    ScoreField::Number(field) => inv.fields.get(&field_key(Kind::ScoreNumber, field))
                        .map(|f| ScoreColumn::Number(&f.fwd)),
                    ScoreField::Geo(field) => inv.fields.get(&field_key(Kind::ScoreGeo, field))
                        .map(|f| ScoreColumn::Geo(&f.geo_fwd)),
                }))
            } else if *kind == "function_score" {
                PreparedScore::UnplannedFunction(body)
            } else {
                PreparedScore::Script {
                    query: crate::search::script_ctx::ScriptScore::new(body),
                    key: crate::search::script_ctx::plan_key(),
                }
            };
            Prepared::Scored { score, inner }
        }
        Direct::Bool(b) => {
            let mut all = |v: &'a [Direct], matched| -> Option<Vec<Prepared<'a>>> {
                v.iter().map(|d| prepare(ctx, inv, d, matched, preps)).collect()
            };
            // The intersection proves membership in each mandatory plan.
            let must = all(&b.must, candidate_matched)?;
            let filter = all(&b.filter, candidate_matched)?;
            let should = all(&b.should, false)?;
            let must_not = all(&b.must_not, false)?;
            Prepared::Bool { b, must, filter, should, must_not }
        }
    })
}

fn tf_of(list: Option<&Vec<(u32, u32)>>, doc: u32) -> u32 {
    match list {
        Some(p) => match p.binary_search_by_key(&doc, |e| e.0) {
            Ok(i) => p[i].1,
            Err(_) => 0,
        },
        None => 0,
    }
}

#[derive(Clone, Copy, Default)]
struct MultiMatchScore {
    matched: bool,
    best: f64,
    sum: f64,
}

impl MultiMatchScore {
    fn add(&mut self, (matched, score): (bool, f64)) {
        if matched {
            self.matched = true;
            self.sum += score;
            if score > self.best {
                self.best = score;
            }
        }
    }

    fn finish(self, most_fields: bool, tie_breaker: f64, boost: f64) -> (bool, f64) {
        if !self.matched {
            (false, 0.0)
        } else if most_fields {
            (true, self.sum * boost)
        } else {
            let other = self.sum - self.best;
            (true, (self.best + tie_breaker * other) * boost)
        }
    }
}

/// The evaluator's result for document `doc` (None: undecidable here).
fn direct_result(idx: &Index, inv: &InvertedIndex, ctx: &QueryCtx, preps: &[&crate::search::eval::RangePrep], p: &Prepared, doc: u32) -> Option<(bool, f64)> {
    Some(match p {
        Prepared::Match(prepared) => prepared.score_doc(doc),
        Prepared::MultiMatch { clauses, most_fields, tie_breaker, boost } => {
            let mut score = MultiMatchScore::default();
            for clause in clauses {
                score.add(clause.score_doc(doc));
            }
            score.finish(*most_fields, *tie_breaker, *boost)
        }
        Prepared::Range { field, prep } => {
            let raw = inv.ids.get(doc as usize)?.as_ref().and_then(|id| idx.doc_values.get(id)).and_then(|dv| dv.get(*field));
            match raw {
                Some(Value::Array(a)) if !a.is_empty() => ctx.range_on_values(preps[*prep], a, 1.0).ok()?,
                Some(Value::Array(_)) | None => (false, 0.0),
                Some(v) => ctx.range_on_values(preps[*prep], std::slice::from_ref(v), 1.0).ok()?,
            }
        }
        Prepared::GeoDistance { query, points } => {
            if let Some(Some((lat, lon))) = points.get(doc as usize) {
                query.evaluate_point(*lat, *lon)
            } else {
                let id = inv.ids.get(doc as usize)?.as_deref()?;
                let values = idx.doc_values.get(id).map_or(&[][..], |dv| {
                    QueryCtx::lookup_slice(dv, &query.field, &query.field)
                });
                query.evaluate(values)
            }
        }
        Prepared::Term { list, boost } => {
            if tf_of(*list, doc) > 0 {
                (true, *boost)
            } else {
                (false, 0.0)
            }
        }
        Prepared::Exists { field, column, boost } => {
            // A document without a value for the field itself can still
            // satisfy exists via a descendant path.
            let matched = column.len_of(doc) > 0 || {
                let id = inv.ids.get(doc as usize)?.as_deref()?;
                crate::search::eval::LazyDoc::new(idx, id).ctx().has_field(field)
            };
            (matched, if matched { *boost } else { 0.0 })
        }
        Prepared::ConstantScore { filter, boost } => {
            let (matched, _) = direct_result(idx, inv, ctx, preps, filter, doc)?;
            (matched, if matched { *boost } else { 0.0 })
        }
        Prepared::All { boost } => (true, *boost),
        Prepared::Scored { score, inner } => {
            let (m, base) = direct_result(idx, inv, ctx, preps, inner, doc)?;
            if !m {
                return Some((false, 0.0));
            }
            // a script error makes the whole result undecidable here: the evaluator reports it
            let id = inv.ids.get(doc as usize)?.as_deref()?;
            let dc = crate::search::eval::LazyDoc::new(idx, id);
            let at = crate::search::painless_doc::DocAt { version: inv.version, ids: &inv.ids, doc };
            match score {
                PreparedScore::Function(plan) => return plan.score(&dc, id, base, at),
                PreparedScore::UnplannedFunction(body) => dc.ctx().function_score_on(body, base).ok()?,
                PreparedScore::Script { query, key } => query.score(&dc, base, Some((*key, at))).ok()?,
            }
        }
        Prepared::Terms { bits, boost } => {
            if bits.get(doc as usize / 64).is_some_and(|w| w & (1 << (doc % 64)) != 0) {
                (true, *boost)
            } else {
                (false, 0.0)
            }
        }
        Prepared::Bool { b, must, filter, should, must_not } => {
            // `eval_bool`, clause by clause and in the same order
            let mut score = 0.0;
            for c in must.iter().chain(filter.iter()) {
                let (m, sc) = direct_result(idx, inv, ctx, preps, c, doc)?;
                if !m {
                    return Some((false, 0.0));
                }
                score += sc;
            }
            if !filter.is_empty() {
                let mut fscore = 0.0;
                for c in filter {
                    fscore += direct_result(idx, inv, ctx, preps, c, doc)?.1;
                }
                score -= fscore;
            }
            let mut should_matched = 0usize;
            for c in should {
                let (m, sc) = direct_result(idx, inv, ctx, preps, c, doc)?;
                if m {
                    should_matched += 1;
                    score += sc;
                }
            }
            let has_positives = !must.is_empty() || !filter.is_empty();
            let msm = match &b.msm {
                Some(spec) => minimum_should_match(spec, should.len(), should_matched),
                None if !has_positives => 1,
                None => 0,
            };
            if !should.is_empty() && should_matched < msm {
                return Some((false, 0.0));
            }
            if must.is_empty() && filter.is_empty() && should.is_empty() && !must_not.is_empty() && !b.adjust {
                return Some((false, 0.0));
            }
            for c in must_not {
                if direct_result(idx, inv, ctx, preps, c, doc)?.0 {
                    return Some((false, 0.0));
                }
            }
            if must.is_empty() && filter.is_empty() && should.is_empty() {
                if !must_not.is_empty() {
                    return Some((true, 0.0));
                }
                return Some((true, b.boost));
            }
            (true, b.boost * score)
        }
    })
}

/// [`Direct`] results of the documents `docs`, on several threads for large sets.
fn direct_results(idx: &Index, inv: &InvertedIndex, d: &Direct, docs: &[u32]) -> Option<Vec<(bool, f64)>> {
    if let Some(boost) = d.candidate_score() {
        return Some(vec![(true, boost); docs.len()]);
    }
    let ctx = QueryCtx::new(idx, "", &NULL);
    // range bounds (and `now`) prepared once per request
    let mut owned = Vec::new();
    let p = prepare(&ctx, inv, d, true, &mut owned)?;
    if let Prepared::MultiMatch { clauses, most_fields, tie_breaker, boost } = &p {
        return Some(multi_match_results(clauses, docs, *most_fields, *tie_breaker, *boost));
    }
    let preps: Vec<&crate::search::eval::RangePrep> = owned.iter().map(|r| &**r).collect();
    if docs.len() < 8192 {
        return docs.iter().map(|&doc| direct_result(idx, inv, &ctx, &preps, &p, doc)).collect();
    }
    use rayon::prelude::*;
    let (p, preps) = (&p, &preps);
    let mut results = vec![(false, 0.0); docs.len()];
    results
        .par_chunks_mut(4096)
        .zip(docs.par_chunks(4096))
        .try_for_each(|(results, docs)| {
            let ctx = QueryCtx::new(idx, "", &NULL);
            for (result, &doc) in results.iter_mut().zip(docs) {
                *result = direct_result(idx, inv, &ctx, preps, p, doc)?;
            }
            Some(())
        })?;
    Some(results)
}

/// Score one field at a time so its posting cursors advance across candidates.
/// Accumulate each document's field scores in query order.
fn multi_match_results(
    clauses: &[PreparedMatch<'_>], docs: &[u32], most_fields: bool, tie_breaker: f64, boost: f64,
) -> Vec<(bool, f64)> {
    let score_chunk = |docs: &[u32]| {
        let mut scores = vec![MultiMatchScore::default(); docs.len()];
        for clause in clauses {
            for (score, field_score) in scores.iter_mut().zip(clause.scores(docs.iter().copied())) {
                score.add(field_score);
            }
        }
        scores.into_iter().map(move |score| score.finish(most_fields, tie_breaker, boost))
    };
    if docs.len() < 8192 {
        return score_chunk(docs).collect();
    }
    use rayon::prelude::*;
    let mut results = vec![(false, 0.0); docs.len()];
    results.par_chunks_mut(4096).zip(docs.par_chunks(4096)).for_each(|(results, docs)| {
        for (result, score) in results.iter_mut().zip(score_chunk(docs)) {
            *result = score;
        }
    });
    results
}

/// For a constant-score query matching the entire index, returns its score
/// if each position in index order represents one visible stored document.
pub fn match_all_page_score(idx: &Index, query: &Map<String, Value>) -> Option<f64> {
    if disabled() || verify() || idx.uuid.is_empty() || !idx.pending.is_empty()
        || idx.order.len() != idx.docs.len()
    {
        return None;
    }
    let score = if query.is_empty() {
        1.0
    } else {
        query.get("match_all")?;
        let ctx = QueryCtx::new(idx, "", &NULL);
        let Direct::All { boost } = direct_query(&ctx, query)? else { return None };
        boost
    } as f32;
    if !score.is_finite() {
        return None;
    }
    with_index(idx, &[], |inv| {
        if !inv.missing.is_empty() || inv.live_count() != idx.docs.len() {
            return None;
        }
        let order = order_docs(idx, inv);
        (!order.dups && !order.docs.contains(&NO_DOC)).then_some(score as f64)
    })
}

/// The documents `query` can match, or None when every document has to be
/// evaluated (unsupported query, or documents without doc values).
pub fn candidates(idx: &Index, query: &Map<String, Value>, extra_values: bool) -> Option<Candidates> {
    search_candidates(idx, query, extra_values, true)
}

/// For field-sorted searches that omit scores, exact posting plans need only
/// establish which documents match.
pub(crate) fn search_candidates(
    idx: &Index, query: &Map<String, Value>, extra_values: bool, needs_scores: bool,
) -> Option<Candidates> {
    if disabled() || extra_values || idx.uuid.is_empty() {
        return None;
    }
    if query.is_empty() {
        // no query: every document, score 1 (`QueryCtx::eval`)
        let mut all = Map::new();
        all.insert("match_all".to_string(), Value::Object(Map::new()));
        return search_candidates(idx, &all, extra_values, needs_scores);
    }
    let ctx = QueryCtx::new(idx, "", &NULL);
    // the query is borrowed for the whole call: node addresses are stable
    PLANS.with(|m| *m.borrow_mut() = Some(Vec::new()));
    let planned = plan(&ctx, query).map(|p| {
        let direct = direct_match(&ctx, query, &p);
        let general = if direct.is_none() { direct_query(&ctx, query) } else { None };
        (p, direct, general)
    });
    PLANS.with(|m| *m.borrow_mut() = None);
    let (p, direct, general) = planned?;
    let membership_only = !needs_scores && (direct.as_ref().is_some_and(|dm| dm.membership_is_exact(&p))
        || match (&general, &p) {
            (Some(Direct::MultiMatch { clauses, .. }), Plan::Or(parts)) => {
                clauses.iter().zip(parts).all(|(dm, plan)| dm.membership_is_exact(plan))
            }
            _ => false,
        });
    let mut keys = Vec::new();
    p.keys(&mut keys);
    if let Some(g) = &general {
        g.keys(idx, &mut keys);
    }
    with_index(idx, &keys, |inv| {
        if keys.iter().any(|k| inv.fields[k].non_numeric) {
            return None;
        }
        if !membership_only {
            if let Some(candidates) = direct.as_ref().and_then(|dm| frequent_match_candidates(idx, inv, dm)) {
                return Some(candidates);
            }
        }
        let order = order_docs(idx, inv);
        let (positions, docs) = candidate_docs(inv, &p, &order);
        if membership_only {
            let results = Some(vec![(true, 0.0); docs.len()]);
            return Some(Candidates { positions, results, dup_ids: order.dups, docs, version: inv.version });
        }
        let mut results = direct.as_ref().map(|dm| match_results(inv, dm, docs.iter().copied()));
        if let Some(g) = &general {
            results = direct_results(idx, inv, g, &docs);
        } else if results.is_none() && matches!(p, Plan::ExactRange(..)) {
            if let Some(bm) = query.get("term").and_then(Value::as_object) {
                let boost = single(bm)
                    .and_then(|(_, raw)| raw.as_object())
                    .and_then(|m| m.get("boost"))
                    .and_then(to_f64)
                    .unwrap_or(1.0);
                results = Some(vec![(true, boost); docs.len()]);
            }
        }
        Some(Candidates { positions, results, dup_ids: order.dups, docs, version: inv.version })
    })
}

/// Runs `f` on the index content version and the id of each doc number
/// (None: dead), with the numbering up to date (None when index-backed
/// execution is off).
pub fn with_doc_ids<R>(idx: &Index, f: impl FnOnce(u64, &[Option<String>]) -> R) -> Option<R> {
    if disabled() || idx.uuid.is_empty() {
        return None;
    }
    Some(with_index(idx, &[], |inv| f(inv.version, &inv.ids)))
}

/// The metric column of a numeric/date field (see `Kind::Metric`) and the
/// index content version it belongs to.
pub fn metric_column(idx: &Index, field: &str) -> Option<(u64, std::sync::Arc<Vec<Option<f64>>>)> {
    if disabled() || idx.uuid.is_empty() || !plain_field(idx, field) {
        return None;
    }
    if !matches!(ftype_of(idx, field).as_str(), "integer" | "long" | "short" | "byte" | "float" | "double" | "half_float" | "scaled_float" | "date") {
        return None;
    }
    let key = field_key(Kind::Metric, field);
    Some(with_index(idx, std::slice::from_ref(&key), |inv| (inv.version, inv.fields[&key].fwd.clone())))
}

/// The doc numbers of the documents at index-order `positions` and the index
/// content version they belong to (None when some position is not indexed).
pub fn doc_numbers_at(idx: &Index, positions: impl Iterator<Item = usize>) -> Option<(u64, Vec<u32>)> {
    if disabled() || idx.uuid.is_empty() {
        return None;
    }
    with_index(idx, &[], |inv| {
        let order = order_docs(idx, inv);
        let nums: Option<Vec<u32>> = positions
            .map(|i| order.docs.get(i).copied().filter(|d| *d != NO_DOC))
            .collect();
        nums.map(|n| (inv.version, n))
    })
}

/// BM25 inputs of a `match` on a text field from the index: docs with the
/// field, their total token count, the document frequency of each query
/// token, the token count of document `id` and the frequency of each query
/// token in it. None when the document is not indexed.
pub struct MatchStats {
    pub total_docs: usize,
    pub total_len: usize,
    pub dfs: Vec<usize>,
    pub dl: usize,
    pub tfs: Vec<usize>,
}

pub fn match_stats(idx: &Index, field: &str, id: &str, qtokens: &[String]) -> Option<MatchStats> {
    if disabled() || idx.uuid.is_empty() || !plain_field(idx, field) {
        return None;
    }
    let key = field_key(Kind::Text, field);
    with_index(idx, std::slice::from_ref(&key), |inv| {
        let f = &inv.fields[&key];
        let doc = inv.doc_of(id)?;
        let dfs = qtokens
            .iter()
            .map(|t| match f.postings.get(t) {
                Some(p) => cached_df(inv, &key, t, p),
                None => 0,
            })
            .collect();
        Some(MatchStats {
            total_docs: f.docs_with,
            total_len: f.sum_len as usize,
            dfs,
            dl: f.len_of(doc) as usize,
            tfs: qtokens.iter().map(|t| f.tf(t, doc) as usize).collect(),
        })
    })
}

thread_local! {
    /// Live document frequencies, keyed by the index content stamp, field and term.
    static DF_CACHE: std::cell::RefCell<std::collections::HashMap<(u64, String, String), usize>> =
        std::cell::RefCell::new(std::collections::HashMap::new());
}

fn cached_df(inv: &InvertedIndex, key: &str, term: &str, p: &[(u32, u32)]) -> usize {
    if inv.dead == 0 {
        return p.len();
    }
    let ck = (inv.version, key.to_string(), term.to_string());
    if let Some(df) = DF_CACHE.with(|c| c.borrow().get(&ck).copied()) {
        return df;
    }
    let df = p.iter().filter(|e| inv.live(e.0)).count();
    DF_CACHE.with(|c| {
        let mut c = c.borrow_mut();
        if c.len() > 4096 {
            c.clear();
        }
        c.insert(ck, df);
    });
    df
}

thread_local! {
    static TRACE_START: std::cell::Cell<Option<std::time::Instant>> = const { std::cell::Cell::new(None) };
}

/// `SLOP_TRACE=true`: prints the time since the last `trace("start")` of this thread.
pub fn trace_on() -> bool {
    static ON: std::sync::OnceLock<bool> = std::sync::OnceLock::new();
    *ON.get_or_init(|| std::env::var("SLOP_TRACE").map(|v| v == "true" || v == "1").unwrap_or(false))
}

pub fn trace(label: &str) {
    if !trace_on() {
        return;
    }
    let now = std::time::Instant::now();
    TRACE_START.with(|s| {
        if label == "start" {
            s.set(Some(now));
        } else if let Some(t) = s.get() {
            eprintln!("[trace] {:>8.2} ms {}", (now - t).as_secs_f64() * 1000.0, label);
        }
    });
}

/// The clauses of a bool occurrence (one query or a list), borrowed: plans
/// are memoized by node address (see `PLANS`).
fn query_list(v: Option<&Value>) -> &[Value] {
    match v {
        Some(Value::Array(a)) => a,
        Some(obj @ Value::Object(_)) => std::slice::from_ref(obj),
        _ => &[],
    }
}
