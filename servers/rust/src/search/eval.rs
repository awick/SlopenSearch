// Query evaluation against indexed (doc values) field values.
// Port of servers/go/eval.go.

use crate::mapping::{mapping_field_def, resolve_alias_field};
use crate::mapping::fields::{preview_value, value_scalar_string, IndexCtx};
use crate::analysis::basic::{analyze, analyze_with, asciifold, auto_fuzziness, english_stem, levenshtein, simple_lower};
use crate::errors::ApiError;
use crate::jsonv::{to_f64, value_to_string};
use crate::model::Index;
use crate::settings::{find_setting, settings_value_int};
use regex::Regex;
use serde_json::{Map, Number, Value};
use std::cell::RefCell;
use std::collections::{BTreeMap, HashMap};
use std::sync::Arc;
use std::thread::LocalKey;
use crate::calendar::{civil_from_days, days_from_civil};

thread_local! {
    /// Match-query corpus statistics (docs with the field, total tokens, document
    /// frequency per query token), keyed by index identity and state, field,
    /// analyzer and query tokens.
    static MATCH_STATS: std::cell::RefCell<std::collections::HashMap<String, (usize, usize, Vec<usize>)>> =
        std::cell::RefCell::new(std::collections::HashMap::new());
}

pub struct QueryCtx<'a> {
    pub idx: &'a Index,
    pub id: String,
    pub doc: &'a Value,
    pub vals: Option<Map<String, Value>>,
    pub scope_path: Option<String>,
    pub scope_obj: Option<Value>,
    pub check_query: Option<Arc<crate::http::security::IndexAccess>>,
}

impl<'a> QueryCtx<'a> {
    pub fn new(idx: &'a Index, id: &str, doc: &'a Value) -> Self {
        QueryCtx {
            idx,
            id: id.to_string(),
            doc,
            vals: None,
            scope_path: None,
            scope_obj: None,
            check_query: None,
        }
    }

    pub fn with_values(
        idx: &'a Index,
        id: &str,
        doc: &'a Value,
        vals: Map<String, Value>,
    ) -> Self {
        QueryCtx {
            idx,
            id: id.to_string(),
            doc,
            vals: Some(vals),
            scope_path: None,
            scope_obj: None,
            check_query: None,
        }
    }

    pub fn with_access(mut self, access: Option<Arc<crate::http::security::IndexAccess>>) -> Self {
        self.check_query = access;
        self
    }

    fn raw_values(&self) -> Option<&Map<String, Value>> {
        if let Some(v) = &self.vals {
            return Some(v);
        }
        self.idx.doc_values.get(&self.id)
    }

    fn nested_allowed(&self, resolved: &str) -> bool {
        let np = match nested_ancestor(self.idx, resolved) {
            Some(p) => p,
            None => return true,
        };
        match &self.scope_path {
            Some(sp) => np == *sp,
            None => mapping_field_def(self.idx, &np)
                .map(|d| {
                    d.get("include_in_parent").and_then(|v| v.as_bool()) == Some(true)
                        || d.get("include_in_root").and_then(|v| v.as_bool()) == Some(true)
                })
                .unwrap_or(false),
        }
    }

    pub fn values(&self, field: &str) -> (Vec<Value>, bool) {
        let resolved = resolve_alias_field(self.idx, field);
        if resolved == "_id" {
            return (vec![Value::String(self.id.clone())], true);
        }
        if !self.nested_allowed(&resolved) {
            return (Vec::new(), false);
        }
        match self.raw_values() {
            Some(dv) => Self::lookup(dv, &resolved, field),
            None => (Vec::new(), false),
        }
    }

    /// `values` over the doc values `dv` instead of this document's.
    pub fn values_in(&self, dv: &Map<String, Value>, field: &str) -> (Vec<Value>, bool) {
        let resolved = resolve_alias_field(self.idx, field);
        if resolved == "_id" {
            return (vec![Value::String(self.id.clone())], true);
        }
        if !self.nested_allowed(&resolved) {
            return (Vec::new(), false);
        }
        Self::lookup(dv, &resolved, field)
    }

    /// The doc values key `values_in` reads `field` from (None: not readable in this scope).
    pub fn values_key(&self, field: &str) -> Option<String> {
        let resolved = resolve_alias_field(self.idx, field);
        if resolved == "_id" || !self.nested_allowed(&resolved) {
            return None;
        }
        Some(resolved)
    }

    pub(super) fn borrowed_values(&self, field: &str) -> &[Value] {
        let Some(resolved) = self.values_key(field) else { return &[] };
        self.raw_values().map_or(&[], |dv| Self::lookup_slice(dv, &resolved, field))
    }

    pub fn lookup(dv: &Map<String, Value>, resolved: &str, field: &str) -> (Vec<Value>, bool) {
        let values = Self::lookup_slice(dv, resolved, field);
        (values.to_vec(), !values.is_empty())
    }

    pub fn lookup_slice<'v>(dv: &'v Map<String, Value>, resolved: &str, field: &str) -> &'v [Value] {
        let value = dv.get(resolved).or_else(|| {
            if resolved != field {
                dv.get(field)
            } else {
                None
            }
        });
        match value {
            Some(Value::Array(values)) => values,
            Some(value) => std::slice::from_ref(value),
            None => &[],
        }
    }

    pub fn has_field(&self, field: &str) -> bool {
        let resolved = resolve_alias_field(self.idx, field);
        if resolved == "_id" {
            return true;
        }
        if !self.nested_allowed(&resolved) {
            return false;
        }
        if let Some(dv) = self.raw_values() {
            if dv.get(&resolved).is_some_and(|v| v.as_array().is_none_or(|a| !a.is_empty())) {
                return true;
            }
            return dv.keys().any(|path| {
                path.strip_prefix(resolved.as_str()).is_some_and(|suffix| suffix.starts_with('.'))
            });
        }
        false
    }

    pub fn values_map(&self) -> Option<&Map<String, Value>> {
        self.raw_values()
    }
}

/// A document's evaluation context, made on first use (index-backed paths that may not
/// need one), or an existing one.
pub enum LazyDoc<'a, 'c> {
    Ready(&'c QueryCtx<'a>),
    Lazy { idx: &'a Index, id: &'a str, cell: std::cell::OnceCell<QueryCtx<'a>> },
}

static NULL_DOC: Value = Value::Null;

impl<'a> LazyDoc<'a, '_> {
    pub fn new(idx: &'a Index, id: &'a str) -> Self {
        LazyDoc::Lazy { idx, id, cell: std::cell::OnceCell::new() }
    }

    pub fn ctx(&self) -> &QueryCtx<'a> {
        match self {
            LazyDoc::Ready(q) => q,
            LazyDoc::Lazy { idx, id, cell } => cell.get_or_init(|| QueryCtx::new(idx, id, idx.docs.get(*id).unwrap_or(&NULL_DOC))),
        }
    }

    pub fn idx(&self) -> &'a Index {
        match self {
            LazyDoc::Ready(q) => q.idx,
            LazyDoc::Lazy { idx, .. } => idx,
        }
    }
}

pub fn array_values(v: &Value) -> Vec<Value> {
    match v {
        Value::Array(a) => a.clone(),
        other => vec![other.clone()],
    }
}

pub fn nested_ancestor(idx: &Index, field: &str) -> Option<String> {
    let parts: Vec<&str> = field.split('.').collect();
    for i in (1..=parts.len()).rev() {
        let prefix = parts[..i].join(".");
        if let Some(def) = mapping_field_def(idx, &prefix) {
            if def.get("type").and_then(|t| t.as_str()) == Some("nested") {
                return Some(prefix);
            }
        }
    }
    None
}

pub fn object_paths(idx: &Index) -> Vec<String> {
    let mut out = Vec::new();
    fn walk(prefix: &str, props: &Map<String, Value>, out: &mut Vec<String>) {
        for (name, raw) in props {
            let def = match raw.as_object() {
                Some(d) => d,
                None => continue,
            };
            let path = if prefix.is_empty() {
                name.clone()
            } else {
                format!("{}.{}", prefix, name)
            };
            if let Some(sub) = def.get("properties").and_then(|p| p.as_object()) {
                out.push(path.clone());
                walk(&path, sub, out);
            }
        }
    }
    if let Some(props) = idx.mappings.get("properties").and_then(|p| p.as_object()) {
        walk("", props, &mut out);
    }
    out
}

// ---------------------------------------------------------------------------
// typed comparisons
// ---------------------------------------------------------------------------

fn num_eq(a: &Value, b: &Value) -> bool {
    if let (Value::Number(na), Value::Number(nb)) = (a, b) {
        if let (Some(x), Some(y)) = (na.as_i64(), nb.as_i64()) {
            return x == y;
        }
        if let (Some(x), Some(y)) = (na.as_u64(), nb.as_u64()) {
            return x == y;
        }
        if let (Some(x), Some(y)) = (na.as_i64(), nb.as_u64()) {
            return x >= 0 && x as u64 == y;
        }
        if let (Some(x), Some(y)) = (na.as_u64(), nb.as_i64()) {
            return y >= 0 && x == y as u64;
        }
        return na.as_f64().unwrap_or(0.0) == nb.as_f64().unwrap_or(0.0);
    }
    false
}

pub fn integer_of(v: &Value) -> Option<i64> {
    match v {
        Value::Number(n) => {
            if let Some(i) = n.as_i64() {
                Some(i)
            } else if let Some(u) = n.as_u64() {
                if u <= i64::MAX as u64 {
                    Some(u as i64)
                } else {
                    None
                }
            } else {
                None
            }
        }
        _ => None,
    }
}

pub fn numeric_equal(a: &Value, b: &Value) -> bool {
    if a.is_number() && b.is_number() {
        return num_eq(a, b);
    }
    match (to_f64(a), to_f64(b)) {
        (Some(af), Some(bf)) => af == bf,
        _ => false,
    }
}

fn numeric_term_equal(ftype: &str, value: &Value, term: &Value) -> bool {
    if matches!(ftype, "float" | "double" | "half_float") {
        return match (to_f64(value), to_f64(term)) {
            (Some(v), Some(t)) => v.to_bits() == t.to_bits(),
            _ => false,
        };
    }
    numeric_equal(value, term)
}

fn cmp_ord(a: &Value, b: &Value) -> Option<i32> {
    if let (Value::Number(na), Value::Number(nb)) = (a, b) {
        if na.as_i64().is_some() && nb.as_i64().is_some() {
            let x = na.as_i64().unwrap_or(0);
            let y = nb.as_i64().unwrap_or(0);
            return Some(if x < y { -1 } else if x > y { 1 } else { 0 });
        }
        if na.as_u64().is_some() && nb.as_u64().is_some() {
            let x = na.as_u64().unwrap_or(0);
            let y = nb.as_u64().unwrap_or(0);
            return Some(if x < y { -1 } else if x > y { 1 } else { 0 });
        }
        if let (Some(x), Some(y)) = (na.as_i64(), nb.as_u64()) {
            if x < 0 {
                return Some(-1);
            }
            let x = x as u64;
            return Some(if x < y { -1 } else if x > y { 1 } else { 0 });
        }
        if let (Some(x), Some(y)) = (na.as_u64(), nb.as_i64()) {
            if y < 0 {
                return Some(1);
            }
            let y = y as u64;
            return Some(if x < y { -1 } else if x > y { 1 } else { 0 });
        }
        let af = na.as_f64().unwrap_or(0.0);
        let bf = nb.as_f64().unwrap_or(0.0);
        return Some(if af < bf { -1 } else if af > bf { 1 } else { 0 });
    }
    match (to_f64(a), to_f64(b)) {
        (Some(af), Some(bf)) => Some(if af < bf {
            -1
        } else if af > bf {
            1
        } else {
            0
        }),
        _ => None,
    }
}

pub fn numeric_less(a: &Value, b: &Value) -> i32 {
    if let Some(c) = cmp_ord(a, b) {
        return c;
    }
    let as_ = value_to_string(a).unwrap_or_default();
    let bs = value_to_string(b).unwrap_or_default();
    match as_.cmp(&bs) {
        std::cmp::Ordering::Less => -1,
        std::cmp::Ordering::Equal => 0,
        std::cmp::Ordering::Greater => 1,
    }
}

// ---------------------------------------------------------------------------
// term value parsing
// ---------------------------------------------------------------------------

fn shard_query_error(root_type: &str, reason: &str) -> ApiError {
    let mut e = ApiError::new("search_phase_execution_exception", "all shards failed", 400);
    let cause = ApiError::new(root_type, reason, 400);
    e.root_cause = Some(Box::new(cause.clone()));
    e.caused_by = Some(Box::new(cause));
    e
}

fn known_query_type(k: &str) -> bool {
    matches!(
        k,
        "match_all" | "match_none" | "term" | "terms" | "ids" | "range" | "exists"
            | "prefix" | "wildcard" | "regexp" | "fuzzy" | "match" | "match_phrase"
            | "match_phrase_prefix" | "match_bool_prefix" | "multi_match" | "bool"
            | "constant_score" | "dis_max" | "boosting" | "nested" | "has_child"
            | "has_parent" | "parent_id" | "script" | "script_score" | "function_score"
            | "query_string" | "simple_query_string" | "combined_fields" | "more_like_this"
            | "rank_feature" | "distance_feature" | "wrapper" | "percolate" | "terms_set"
            | "span_term" | "span_near" | "span_or" | "span_first" | "span_not"
            | "span_containing" | "span_within" | "span_multi" | "intervals"
            | "random_score" | "knn" | "geo_distance" | "geo_bounding_box" | "geo_polygon"
            | "geo_shape"
    )
}

fn query_leaf_field(body: &Value) -> Option<(String, Value)> {
    let m = body.as_object()?;
    for (k, v) in m {
        if k != "boost" && k != "_name" {
            let val = v
                .as_object()
                .and_then(|o| o.get("value").cloned())
                .unwrap_or_else(|| v.clone());
            return Some((k.clone(), val));
        }
    }
    None
}

pub fn validate_query(idx: &Index, q: &Map<String, Value>) -> Result<(), ApiError> {
    for (key, body) in q {
        if !known_query_type(key) {
            let mut e = ApiError::parsing(&format!("unknown query [{}]", key));
            e.caused_by = Some(Box::new(ApiError::new(
                "named_object_not_found_exception",
                &format!("[{}] unknown query", key),
                400,
            )));
            return Err(e);
        }
        match key.as_str() {
            "term" => {
                if let Some((field, val)) = query_leaf_field(body) {
                    let def = mapping_field_def(idx, &field).cloned().unwrap_or_default();
                    let ftype = def.get("type").and_then(|t| t.as_str()).unwrap_or("");
                    if ftype == "knn_vector" {
                        return Err(crate::search::knn_query::exact_search_err(idx, &field));
                    }
                    if def.get("index").and_then(|v| v.as_bool()) == Some(false) {
                        let dv = def.get("doc_values").and_then(|v| v.as_bool());
                        let reason = if dv == Some(false) {
                            format!("failed to create query: Cannot search on field [{}] since it is both not indexed, and does not have doc_values enabled.", field)
                        } else if ftype == "text" {
                            format!("failed to create query: Cannot search on field [{}] since it is not indexed.", field)
                        } else {
                            String::new()
                        };
                        if !reason.is_empty() {
                            return Err(crate::search::eval_extra::shard_error(
                                400,
                                "query_shard_exception",
                                &reason,
                            ));
                        }
                    }
                    match ftype {
                        "integer" | "long" | "short" | "byte" | "unsigned_long"
                        | "float" | "double" | "half_float" | "scaled_float" => {
                            let bad = match &val {
                                Value::String(s) => s.parse::<f64>().is_err(),
                                Value::Number(_) => false,
                                Value::Bool(_) => true,
                                _ => true,
                            };
                            if bad {
                                return Err(typed_value_error(idx, ftype, &val));
                            }
                        }
                        "date" | "date_nanos" => {
                            if let Ok(()) = parse_query_date(&def, &val, "", false).map(|_| ()) {
                            } else {
                                return Err(typed_value_error(idx, ftype, &val));
                            }
                        }
                        "boolean" => {
                            let ctx = IndexCtx::query_ctx();
                            if ctx.parse_boolean_value("_value", &val).is_err() {
                                return Err(typed_value_error(idx, ftype, &val));
                            }
                        }
                        "ip" => {
                            if let Some(s) = value_scalar_string(&val) {
                                let bad = if s.contains('/') {
                                    crate::mapping::fields::canonical_ip(&s).is_err()
                                } else {
                                    s.parse::<std::net::IpAddr>().is_err()
                                };
                                if bad {
                                    return Err(typed_value_error(idx, ftype, &val));
                                }
                            }
                        }
                        _ => {}
                    }
                }
            }
            "match" | "match_phrase" | "match_phrase_prefix" | "match_bool_prefix" => {
                if let Some((field, _)) = query_leaf_field(body) {
                    let def = mapping_field_def(idx, &field).cloned().unwrap_or_default();
                    let ftype = def.get("type").and_then(|t| t.as_str()).unwrap_or("");
                    if def.get("index").and_then(|v| v.as_bool()) == Some(false) {
                        let dv = def.get("doc_values").and_then(|v| v.as_bool());
                        let reason = if dv == Some(false) {
                            format!("failed to create query: Cannot search on field [{}] since it is both not indexed, and does not have doc_values enabled.", field)
                        } else if ftype == "text" {
                            format!("failed to create query: Cannot search on field [{}] since it is not indexed.", field)
                        } else {
                            String::new()
                        };
                        if !reason.is_empty() {
                            return Err(crate::search::eval_extra::shard_error(
                                400,
                                "query_shard_exception",
                                &reason,
                            ));
                        }
                    }
                }
            }
            "range" => {
                if let Some(m) = body.as_object() {
                    for (field, spec) in m {
                        if field == "boost" || field == "_name" || field == "relation" {
                            continue;
                        }
                        if let Some(tz) = spec.get("time_zone").and_then(|v| v.as_str()) {
                            if let Err(e) = crate::calendar::Zone::cached(tz) {
                                let reason = format!("{}: {}", e.java_class(), e.message);
                                return Err(ApiError::new("illegal_argument_exception", &reason, 400)
                                    .caused_by(e.to_api()));
                            }
                        }
                        let def = mapping_field_def(idx, field).cloned().unwrap_or_default();
                        let ftype = def.get("type").and_then(|t| t.as_str()).unwrap_or("");
                        let numeric = matches!(
                            ftype,
                            "integer" | "long" | "short" | "byte" | "unsigned_long"
                                | "float" | "double" | "half_float" | "scaled_float"
                        );
                        if numeric {
                            if let Some(bounds) = spec.as_object() {
                                for (k, v) in bounds {
                                    if matches!(k.as_str(), "gte" | "gt" | "lte" | "lt") {
                                        let bad = match v {
                                            Value::String(s) => s.parse::<f64>().is_err(),
                                            Value::Number(_) => false,
                                            Value::Bool(_) => true,
                                            Value::Null => false,
                                            _ => true,
                                        };
                                        if bad {
                                            return Err(typed_value_error(idx, ftype, v));
                                        }
                                    }
                                }
                            }
                        }
                        break;
                    }
                }
            }
            "bool" => {
                if let Some(bm) = body.as_object() {
                    for k in ["must", "should", "filter", "must_not"] {
                        if let Some(cl) = bm.get(k) {
                            let items: Vec<&Value> = match cl {
                                Value::Array(a) => a.iter().collect(),
                                other => vec![other],
                            };
                            for item in items {
                                if let Some(sub) = item.as_object() {
                                    validate_query(idx, sub)?;
                                }
                            }
                        }
                    }
                }
            }
            "constant_score" => {
                if let Some(f) = body.get("filter").and_then(|v| v.as_object()) {
                    validate_query(idx, f)?;
                }
            }
            "function_score" => {
                if let Some(f) = body.get("query").and_then(|v| v.as_object()) {
                    validate_query(idx, f)?;
                }
            }
            "dis_max" => {
                if let Some(arr) = body.get("queries").and_then(|v| v.as_array()) {
                    for item in arr {
                        if let Some(sub) = item.as_object() {
                            validate_query(idx, sub)?;
                        }
                    }
                }
            }
            "nested" | "has_child" | "has_parent" => {
                if let Some(f) = body.get("query").and_then(|v| v.as_object()) {
                    validate_query(idx, f)?;
                }
            }
            _ => {}
        }
    }
    Ok(())
}

fn typed_value_error(idx: &Index, ftype: &str, v: &Value) -> ApiError {
    let text = value_to_string(v).unwrap_or_else(|| preview_value(v));
    match ftype {
        "date" | "date_nanos" | "date_range" => shard_query_error(
            "parse_exception",
            &format!("failed to parse date field [{}]", text),
        ),
        "boolean" => shard_query_error(
            "query_shard_exception",
            &format!(
                "failed to create query: Can't parse boolean value [{}], expected [true] or [false]",
                text
            ),
        ),
        "ip" | "ip_range" => {
            let reason = if text.contains('/') {
                match crate::mapping::fields::canonical_ip(&text) {
                    Err(ones) if ones > 0 => format!(
                        "failed to create query: Illegal prefix length [{}] in [{}]. Must be 0-32 for IPv4 ranges, 0-128 for IPv6 ranges",
                        ones, text
                    ),
                    _ => format!(
                        "failed to create query: '{}' is not an IP string literal.",
                        text
                    ),
                }
            } else {
                format!("failed to create query: '{}' is not an IP string literal.", text)
            };
            shard_query_error("query_shard_exception", &reason)
        }
        _ => crate::search::knn_query::shard_err(
            idx,
            &format!("For input string: \"{}\"", text),
            "number_format_exception",
        ),
    }
}

fn multiterm_type_error(qt: &str, field: &str, ftype: &str) -> ApiError {
    shard_query_error(
        "query_shard_exception",
        &format!(
            "Can only use {} queries on keyword and text fields - not on [{}] which is of type [{}]",
            qt, field, ftype
        ),
    )
}

pub fn parse_term_value(
    ftype: &str,
    def: &Map<String, Value>,
    v: &Value,
) -> Result<Vec<Value>, ApiError> {
    match ftype {
        "integer" | "long" | "short" | "byte" | "unsigned_long" => {
            let ctx = IndexCtx::query_ctx();
            match ctx.parse_int_value("_value", ftype, def, v) {
                Ok(parsed) => Ok(vec![parsed]),
                Err(_) => Err(ApiError::new(
                    "illegal_argument_exception",
                    &format!("failed to parse value [{}] as {}", preview_value(v), ftype),
                    400,
                )),
            }
        }
        "float" | "double" | "half_float" | "scaled_float" => {
            let ctx = IndexCtx::query_ctx();
            match ctx.parse_float_value("_value", ftype, def, v) {
                Ok(parsed) => Ok(vec![parsed]),
                Err(_) => Err(ApiError::new(
                    "illegal_argument_exception",
                    &format!("failed to parse value [{}] as {}", preview_value(v), ftype),
                    400,
                )),
            }
        }
        "boolean" => {
            let ctx = IndexCtx::query_ctx();
            match ctx.parse_boolean_value("_value", v) {
                Ok(parsed) => Ok(vec![parsed]),
                Err(e) => Err(e),
            }
        }
        "date" | "date_nanos" => {
            let ctx = IndexCtx::query_ctx();
            match ctx.parse_date_value("_value", ftype, def, v) {
                Ok(parsed) => Ok(vec![parsed]),
                Err(e) => Err(e),
            }
        }
        "ip" => {
            let ctx = IndexCtx::query_ctx();
            match ctx.parse_ip_value("_value", v) {
                Ok(parsed) => Ok(vec![parsed]),
                Err(e) => Err(e),
            }
        }
        "integer_range" | "float_range" | "long_range" | "double_range" | "date_range"
        | "ip_range" => {
            let ctx = IndexCtx::query_ctx();
            let base = ftype.trim_end_matches("_range");
            match base {
                "date" => Ok(vec![ctx.parse_date_value("_value", "date", def, v)?]),
                "ip" => Ok(vec![ctx.parse_ip_value("_value", v)?]),
                "integer" | "long" => Ok(vec![ctx.parse_int_value("_value", base, def, v)?]),
                "float" | "double" => Ok(vec![ctx.parse_float_value("_value", base, def, v)?]),
                _ => Ok(vec![v.clone()]),
            }
        }
        _ => {
            let s = value_scalar_string(v).unwrap_or_else(|| preview_value(v));
            Ok(vec![Value::String(s)])
        }
    }
}

// ---------------------------------------------------------------------------
// ip helpers
// ---------------------------------------------------------------------------

pub fn ip_to_bytes(s: &str) -> Option<Vec<u8>> {
    if let Ok(addr) = s.parse::<std::net::IpAddr>() {
        match addr {
            std::net::IpAddr::V4(v4) => Some(v4.octets().to_vec()),
            std::net::IpAddr::V6(v6) => Some(v6.octets().to_vec()),
        }
    } else {
        None
    }
}

pub fn ip_to_16(s: &str) -> Option<[u8; 16]> {
    let addr = s.parse::<std::net::IpAddr>().ok()?;
    match addr {
        std::net::IpAddr::V4(v4) => {
            let mut out = [0u8; 16];
            out[10] = 0xff;
            out[11] = 0xff;
            out[12..].copy_from_slice(&v4.octets());
            Some(out)
        }
        std::net::IpAddr::V6(v6) => Some(v6.octets()),
    }
}

pub fn ip_contains(host: &str, needle: &str) -> bool {
    if needle.contains('/') {
        let mut parts = needle.splitn(2, '/');
        let net = parts.next().unwrap_or("");
        let len: u32 = match parts.next().and_then(|l| l.parse().ok()) {
            Some(l) => l,
            None => return false,
        };
        let host_bytes = match ip_to_bytes(host) {
            Some(b) => b,
            None => return false,
        };
        let net_bytes = match ip_to_bytes(net) {
            Some(b) => b,
            None => return false,
        };
        if host_bytes.len() != net_bytes.len() {
            return false;
        }
        let total = (host_bytes.len() * 8) as u32;
        if len > total {
            return false;
        }
        let mut remaining = len;
        for (h, n) in host_bytes.iter().zip(net_bytes.iter()) {
            if remaining == 0 {
                return true;
            }
            let bits = remaining.min(8) as u8;
            let mask = if bits == 0 {
                0u8
            } else {
                (!0u8) << (8 - bits)
            };
            if h & mask != n & mask {
                return false;
            }
            remaining = remaining.saturating_sub(8);
        }
        return true;
    }
    match canonical_ip(needle) {
        Ok(c) => host == c,
        Err(_) => false,
    }
}

pub fn canonical_ip(s: &str) -> Result<String, i32> {
    crate::mapping::fields::canonical_ip(s)
}

fn compare_ip_literal(a: &str, b: &str) -> i32 {
    if b.contains('/') {
        if ip_contains(a, b) {
            return 0;
        }
        return 1;
    }
    match (ip_to_16(a), ip_to_16(b)) {
        (Some(ab), Some(bb)) => match ab.cmp(&bb) {
            std::cmp::Ordering::Less => -1,
            std::cmp::Ordering::Equal => 0,
            std::cmp::Ordering::Greater => 1,
        },
        _ => match a.cmp(b) {
            std::cmp::Ordering::Less => -1,
            std::cmp::Ordering::Equal => 0,
            std::cmp::Ordering::Greater => 1,
        },
    }
}

pub fn parse_query_date(
    def: &Map<String, Value>,
    v: &Value,
    tz: &str,
    round_up: bool,
) -> Result<Value, ApiError> {
    let ctx = IndexCtx::query_ctx();
    let typ = if def.get("type").and_then(|t| t.as_str()) == Some("date_nanos") {
        "date_nanos"
    } else {
        "date"
    };
    let mut scalar = v.clone();
    if let Some(m) = v.as_object() {
        if let Some(mv) = m.get("value") {
            scalar = mv.clone();
        }
    }
    if let Value::String(s) = &scalar {
        let use_math = typ == "date" || s.contains("||") || s.starts_with("now");
        if use_math {
            if let Some(ms) = parse_date_math(def, s, tz, round_up) {
                return Ok(Value::Number(Number::from(if typ == "date_nanos" {
                    ms.saturating_mul(1_000_000)
                } else {
                    ms
                })));
            }
        }
    }
    match ctx.parse_date_value("_value", typ, def, &scalar) {
        Ok(parsed) => Ok(parsed),
        Err(e) => Err(ApiError::new(
            "search_phase_execution_exception",
            &format!("failed to parse date field [{}]", preview_value(&scalar)),
            400,
        )
        .caused_by(e)),
    }
}

fn date_floor(ms: i64, unit: char) -> i64 {
    match unit {
        'y' => {
            let (y, _, _) = civil_from_days(ms.div_euclid(86_400_000));
            days_from_civil(y, 1, 1) * 86_400_000
        }
        'M' => {
            let (y, m, _) = civil_from_days(ms.div_euclid(86_400_000));
            days_from_civil(y, m, 1) * 86_400_000
        }
        'w' => {
            let day = ms.div_euclid(86_400_000);
            let weekday = (day + 3).rem_euclid(7);
            (day - weekday) * 86_400_000
        }
        'd' => ms.div_euclid(86_400_000) * 86_400_000,
        'h' => ms.div_euclid(3_600_000) * 3_600_000,
        'm' => ms.div_euclid(60_000) * 60_000,
        's' => ms.div_euclid(1000) * 1000,
        _ => ms,
    }
}

fn date_unit_ms(unit: char) -> Option<i64> {
    match unit {
        'y' => Some(365 * 86_400_000),
        'M' => Some(30 * 86_400_000),
        'w' => Some(7 * 86_400_000),
        'd' => Some(86_400_000),
        'h' => Some(3_600_000),
        'm' => Some(60_000),
        's' => Some(1000),
        _ => None,
    }
}

fn add_date_math(ms: i64, n: i64, unit: char) -> i64 {
    match unit {
        'y' | 'M' => {
            let (mut y, mut mo, d) = civil_from_days(ms.div_euclid(86_400_000));
            let rem = ms.rem_euclid(86_400_000);
            if unit == 'y' {
                y += n;
            } else {
                mo += n;
                while mo > 12 {
                    mo -= 12;
                    y += 1;
                }
                while mo < 1 {
                    mo += 12;
                    y -= 1;
                }
            }
            days_from_civil(y, mo, d) * 86_400_000 + rem
        }
        _ => {
            let mult = date_unit_ms(unit).unwrap_or(0);
            ms + n * mult
        }
    }
}

fn parse_date_math(def: &Map<String, Value>, raw: &str, tz: &str, round_up: bool) -> Option<i64> {
    let (base, math) = if let Some(i) = raw.find("||") {
        (&raw[..i], Some(&raw[i + 2..]))
    } else if raw.starts_with("now") && raw.len() > 3 {
        ("now", Some(&raw[3..]))
    } else {
        (raw, None)
    };
    let date_only = !base.contains('T') && !base.contains(' ')
        && !math.map(|m| m.contains('/')).unwrap_or(false);
    let explicit_offset = base.ends_with('Z')
        || base.rfind(['+', '-']).map(|i| i > 10).unwrap_or(false);
    // the math and the rounding happen in `time_zone`; a date without an offset
    // of its own is local to it as well
    let zone = match tz {
        "" => None,
        z => crate::calendar::Zone::cached(z).ok(),
    };
    let mut ms = if base == "now" {
        let now = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .ok()?
            .as_millis() as i64;
        now + zone.as_ref().map_or(0, |z| z.offset_ms(now))
    } else {
        let parsed = crate::mapping::fields::parse_date_any(def, base)?;
        match &zone {
            Some(z) if explicit_offset => parsed + z.offset_ms(parsed),
            _ => parsed,
        }
    };
    if let Some(math) = math {
        let mut rest = math;
        while !rest.is_empty() {
            let mut chars = rest.char_indices();
            let sign = match chars.next() {
                Some((_, '+')) => 1i64,
                Some((_, '-')) => -1i64,
                Some((_, '/')) => {
                    let unit = rest.chars().nth(1)?;
                    ms = date_floor(ms, unit);
                    if round_up {
                        if let Some(step) = date_unit_ms(unit) {
                            if matches!(unit, 'y' | 'M') {
                                let (y, mo, _) = civil_from_days(ms.div_euclid(86_400_000));
                                let next = if unit == 'y' {
                                    days_from_civil(y + 1, 1, 1)
                                } else if mo == 12 {
                                    days_from_civil(y + 1, 1, 1)
                                } else {
                                    days_from_civil(y, mo + 1, 1)
                                };
                                ms = next * 86_400_000 - 1;
                            } else {
                                ms += step - 1;
                            }
                        }
                    }
                    rest = &rest[2..];
                    continue;
                }
                _ => return None,
            };
            let mut end = 1usize;
            for (i, c) in rest.char_indices().skip(1) {
                if c.is_ascii_digit() {
                    end = i + 1;
                } else {
                    break;
                }
            }
            if end == 1 {
                return None;
            }
            let n: i64 = rest[1..end].parse().ok()?;
            let unit = rest[end..].chars().next()?;
            ms = add_date_math(ms, sign * n, unit);
            rest = &rest[end + unit.len_utf8()..];
        }
    }
    if date_only && round_up {
        ms += 86_400_000 - 1;
    }
    if let Some(z) = zone {
        ms = z.local_to_epoch_ms(ms);
    }
    Some(ms)
}

// ---------------------------------------------------------------------------
// range helpers
// ---------------------------------------------------------------------------

fn in_range_field(rng: &Map<String, Value>, v: &Value) -> bool {
    let (mut lower, mut has_lower) = match rng.get("gte") {
        Some(l) => (l.clone(), true),
        None => (Value::Null, false),
    };
    let (mut upper, mut has_upper) = match rng.get("lte") {
        Some(u) => (u.clone(), true),
        None => (Value::Null, false),
    };
    if !has_lower {
        if let Some(val) = rng.get("gt") {
            lower = val.clone();
            has_lower = true;
        }
    }
    if !has_upper {
        if let Some(val) = rng.get("lt") {
            upper = val.clone();
            has_upper = true;
        }
    }
    if has_lower {
        let op = if rng.contains_key("gt") { "gt" } else { "gte" };
        let c = compare_any(&lower, v);
        if op == "gte" && c > 0 {
            return false;
        }
        if op == "gt" && c >= 0 {
            return false;
        }
    }
    if has_upper {
        let op = if rng.contains_key("lt") { "lt" } else { "lte" };
        let c = compare_any(&upper, v);
        if op == "lte" && c < 0 {
            return false;
        }
        if op == "lt" && c <= 0 {
            return false;
        }
    }
    true
}

pub fn compare_any(a: &Value, b: &Value) -> i32 {
    if let (Value::String(sa), Value::String(sb)) = (a, b) {
        if let (Some(x), Some(y)) = (ip_to_16(sa), ip_to_16(sb)) {
            return match x.cmp(&y) {
                std::cmp::Ordering::Less => -1,
                std::cmp::Ordering::Equal => 0,
                std::cmp::Ordering::Greater => 1,
            };
        }
        return match sa.cmp(sb) {
            std::cmp::Ordering::Less => -1,
            std::cmp::Ordering::Equal => 0,
            std::cmp::Ordering::Greater => 1,
        };
    }
    if let Value::String(sa) = a {
        let bs = preview_value(b);
        return match sa.as_str().cmp(bs.as_str()) {
            std::cmp::Ordering::Less => -1,
            std::cmp::Ordering::Equal => 0,
            std::cmp::Ordering::Greater => 1,
        };
    }
    numeric_less(a, b)
}

fn range_relation(
    relation: &str,
    q_lower: &Value,
    q_upper: &Value,
    has_lower: bool,
    has_upper: bool,
    lower_inclusive: bool,
    upper_inclusive: bool,
    stored: &Map<String, Value>,
) -> bool {
    let (mut s_lower, s_has_lower, mut s_lower_inc) = match stored.get("gte") {
        Some(l) => (l.clone(), true, true),
        None => match stored.get("gt") {
            Some(l) => (l.clone(), true, false),
            None => (Value::Null, false, true),
        },
    };
    let (mut s_upper, s_has_upper, mut s_upper_inc) = match stored.get("lte") {
        Some(u) => (u.clone(), true, true),
        None => match stored.get("lt") {
            Some(u) => (u.clone(), true, false),
            None => (Value::Null, false, true),
        },
    };
    if !s_has_lower {
        s_lower = Value::Null;
    }
    if !s_has_upper {
        s_upper = Value::Null;
    }
    let _ = &mut s_lower;
    let _ = &mut s_upper;
    let _ = &mut s_lower_inc;
    let _ = &mut s_upper_inc;
    let low_cmp = if has_lower && s_has_lower {
        Some(compare_any(&s_lower, q_lower))
    } else {
        None
    };
    let up_cmp = if has_upper && s_has_upper {
        Some(compare_any(&s_upper, q_upper))
    } else {
        None
    };
    let intersects = {
        let (lower_val, lower_inc) = if has_lower && s_has_lower {
            match compare_any(&s_lower, q_lower) {
                c if c > 0 => (s_lower.clone(), s_lower_inc),
                c if c < 0 => (q_lower.clone(), lower_inclusive),
                _ => (q_lower.clone(), lower_inclusive && s_lower_inc),
            }
        } else if has_lower {
            (q_lower.clone(), lower_inclusive)
        } else if s_has_lower {
            (s_lower.clone(), s_lower_inc)
        } else {
            (Value::Null, true)
        };
        let (upper_val, upper_inc) = if has_upper && s_has_upper {
            match compare_any(&s_upper, q_upper) {
                c if c < 0 => (s_upper.clone(), s_upper_inc),
                c if c > 0 => (q_upper.clone(), upper_inclusive),
                _ => (q_upper.clone(), upper_inclusive && s_upper_inc),
            }
        } else if has_upper {
            (q_upper.clone(), upper_inclusive)
        } else if s_has_upper {
            (s_upper.clone(), s_upper_inc)
        } else {
            (Value::Null, true)
        };
        let has_l = has_lower || s_has_lower;
        let has_u = has_upper || s_has_upper;
        if has_l && has_u {
            match compare_any(&lower_val, &upper_val) {
                c if c > 0 => false,
                c if c == 0 => lower_inc && upper_inc,
                _ => true,
            }
        } else {
            true
        }
    };
    match relation.to_uppercase().as_str() {
        "" | "INTERSECTS" => intersects,
        "CONTAINS" => {
            if (!has_lower && s_has_lower) || (!has_upper && s_has_upper) {
                return false;
            }
            if let Some(c) = low_cmp {
                if c > 0 || (c == 0 && !s_lower_inc && lower_inclusive) {
                    return false;
                }
            }
            if let Some(c) = up_cmp {
                if c < 0 || (c == 0 && !s_upper_inc && upper_inclusive) {
                    return false;
                }
            }
            true
        }
        "WITHIN" => {
            if (has_lower && !s_has_lower) || (has_upper && !s_has_upper) {
                return false;
            }
            if let Some(c) = low_cmp {
                if c < 0 || (c == 0 && !lower_inclusive && s_lower_inc) {
                    return false;
                }
            }
            if let Some(c) = up_cmp {
                if c > 0 || (c == 0 && !upper_inclusive && s_upper_inc) {
                    return false;
                }
            }
            true
        }
        _ => intersects,
    }
}

// ---------------------------------------------------------------------------
// term-level queries
// ---------------------------------------------------------------------------

impl<'a> QueryCtx<'a> {
    pub fn eval_term(&self, field: &str, raw: &Value, boost: f64) -> Result<(bool, f64), ApiError> {
        if field == "_routing" || field == "_id" {
            let want = raw
                .as_str()
                .map(|s| s.to_string())
                .or_else(|| raw.get("value").and_then(|v| v.as_str()).map(|s| s.to_string()))
                .unwrap_or_default();
            let have = if field == "_id" {
                Some(self.id.clone())
            } else {
                self.idx.routing.get(&self.id).cloned()
            };
            return Ok(match have {
                Some(h) if h == want => (true, boost),
                _ => (false, 0.0),
            });
        }
        let term_ftype = mapping_field_def(self.idx, field)
            .and_then(|d| d.get("type"))
            .and_then(|t| t.as_str())
            .unwrap_or("");
        if term_ftype == "binary" {
            return Err(shard_query_error(
                "query_shard_exception",
                "Binary fields do not support searching",
            ));
        }
        let mut val = raw.clone();
        let mut fuzz = 0usize;
        let mut case_insensitive = false;
        if let Some(m) = raw.as_object() {
            for k in m.keys() {
                if !matches!(
                    k.as_str(),
                    "value" | "boost" | "case_insensitive" | "fuzziness" | "_name"
                ) {
                    return Err(ApiError::parsing(&format!(
                        "[term] query does not support [{}]",
                        k
                    )));
                }
            }
            if let Some(v) = m.get("value") {
                val = v.clone();
            }
            if let Some(f) = m.get("fuzziness") {
                if let Some(n) = fuzziness_value(f, &preview_value(&val)) {
                    fuzz = n;
                }
            }
            if let Some(ci) = m.get("case_insensitive") {
                match ci.as_bool() {
                    Some(b) => case_insensitive = b,
                    None => {
                        return Err(ApiError::new(
                            "illegal_argument_exception",
                            &format!(
                                "Failed to parse value [{}] as only [true] or [false] are allowed.",
                                preview_value(ci)
                            ),
                            400,
                        ))
                    }
                }
            }
        }
        let mut boost = boost;
        if let Some(m) = raw.as_object() {
            if let Some(b) = m.get("boost").and_then(to_f64) {
                boost *= b;
            }
        }
        val = crate::mapping::fields::normalize_query_value(self.idx, field, &val);
        if let Some((base, name)) = field.split_once('#') {
            let bdef = mapping_field_def(self.idx, base).cloned().unwrap_or_default();
            if bdef.get("type").and_then(|t| t.as_str()) == Some("join") {
                let want = value_scalar_string(&val).unwrap_or_default();
                if self.id == want {
                    let (jname, _) = crate::search::eval_extra::join_parts(self.doc.get(base));
                    if jname == name {
                        return Ok((true, boost));
                    }
                }
                if self.idx.routing.get(&self.id).map(|r| r.as_str()) == Some(want.as_str()) {
                    let (jname, _) = crate::search::eval_extra::join_parts(self.doc.get(base));
                    if jname != name {
                        return Ok((true, boost));
                    }
                }
                return Ok((false, 0.0));
            }
        }
        let def = mapping_field_def(self.idx, field).cloned().unwrap_or_default();
        let ftype = def
            .get("type")
            .and_then(|t| t.as_str())
            .unwrap_or("")
            .to_string();
        if matches!(ftype.as_str(), "integer" | "long" | "short" | "byte" | "unsigned_long") {
            if let Some(f) = val.as_f64() {
                if f.fract() != 0.0 {
                    return Ok((false, 0.0));
                }
            }
        }
        let (vals, present) = self.values(field);
        if !present {
            return Ok((false, 0.0));
        }
        match ftype.as_str() {
            "" => {
                let term = value_scalar_string(&val).unwrap_or_default();
                for v in &vals {
                    if v.is_null() {
                        continue;
                    }
                    let vs = value_scalar_string(v).unwrap_or_default();
                    if vs == term {
                        return Ok((true, boost));
                    }
                }
                Ok((false, 0.0))
            }
            "text" | "match_only_text" | "search_as_you_type" => {
                let term = match value_scalar_string(&val) {
                    Some(t) => t,
                    None => return Err(ApiError::parsing("failed to parse term value")),
                };
                let want = if case_insensitive {
                    term.to_ascii_lowercase()
                } else {
                    term.clone()
                };
                for v in &vals {
                    let s = value_scalar_string(v).unwrap_or_default();
                    for tok in self.doc_tokens(field, &s) {
                        if tok == want {
                            return Ok((true, boost));
                        }
                    }
                }
                Ok((false, 0.0))
            }
            "keyword" | "constant_keyword" | "wildcard" | "flat_object" | "binary" => {
                let term = match value_scalar_string(&val) {
                    Some(t) => t,
                    None => return Ok((false, 0.0)),
                };
                let want = if case_insensitive {
                    term.to_ascii_lowercase()
                } else {
                    term.clone()
                };
                for v in &vals {
                    if let Some(s) = value_scalar_string(v) {
                        let have = if case_insensitive {
                            s.to_ascii_lowercase()
                        } else {
                            s
                        };
                        if have == want {
                            return Ok((true, boost));
                        }
                    }
                }
                Ok((false, 0.0))
            }
            "completion" => Ok((false, 0.0)),
            "rank_feature" | "rank_features" => {
                return Err(shard_query_error(
                    "illegal_argument_exception",
                    "failed to create query: Queries on [rank_feature] fields are not supported",
                ))
            }
            "token_count" => {
                let parsed = parse_term_value(&ftype, &def, &val)
                    .map_err(|_| typed_value_error(self.idx, &ftype, &val))?;
                for v in &vals {
                    if numeric_equal(v, &parsed[0]) {
                        return Ok((true, boost));
                    }
                }
                Ok((false, 0.0))
            }
            "geo_point" | "geo_shape" => Err(ApiError::parsing("failed to parse term value")),
            "join" => {
                let term = value_scalar_string(&val).unwrap_or_default();
                for v in &vals {
                    match v {
                        Value::String(s) => {
                            if *s == term {
                                return Ok((true, boost));
                            }
                        }
                        Value::Object(m) => {
                            if m.get("name").and_then(|n| n.as_str()) == Some(term.as_str()) {
                                return Ok((true, boost));
                            }
                        }
                        _ => {}
                    }
                }
                Ok((false, 0.0))
            }
            "ip_range" => {
                if let Some(s) = value_scalar_string(&val) {
                    if s.contains('/') {
                        let reason = format!("failed to create query: '{}' is not an IP string literal.", s);
                        let mut e = ApiError::new("search_phase_execution_exception", &reason, 400);
                        e.root_cause = Some(Box::new(ApiError::new("illegal_argument_exception", &reason, 400)));
                        return Err(e);
                    }
                }
                self.term_range(&def, &ftype, &val, &vals, boost)
            }
            "integer_range" | "float_range" | "long_range" | "double_range" | "date_range" => {
                self.term_range(&def, &ftype, &val, &vals, boost)
            }
            "ip" => {
                let term = match value_scalar_string(&val) {
                    Some(t) => t,
                    None => return Err(ApiError::parsing("failed to parse ip")),
                };
                let bad = if term.contains('/') {
                    crate::mapping::fields::canonical_ip(&term).is_err()
                } else {
                    term.parse::<std::net::IpAddr>().is_err()
                };
                if bad {
                    let reason = if term.contains('/') {
                        match crate::mapping::fields::canonical_ip(&term) {
                            Err(ones) if ones > 0 => format!(
                                "failed to create query: Illegal prefix length [{}] in [{}]. Must be 0-32 for IPv4 ranges, 0-128 for IPv6 ranges",
                                ones, term
                            ),
                            _ => format!(
                                "failed to create query: '{}' is not an IP string literal.",
                                term
                            ),
                        }
                    } else {
                        format!("failed to create query: '{}' is not an IP string literal.", term)
                    };
                    return Err(shard_query_error("query_shard_exception", &reason));
                }
                for v in &vals {
                    let s = value_to_string(v).unwrap_or_default();
                    if ip_contains(&s, &term) {
                        return Ok((true, boost));
                    }
                }
                Ok((false, 0.0))
            }
            "date" | "date_nanos" => {
                if let Value::String(sv) = &val {
                    if !sv.contains('T') && !sv.contains(' ') {
                        let start = parse_query_date(&def, &val, "", false)?;
                        let end = parse_query_date(&def, &val, "", true)?;
                        for v in &vals {
                            if numeric_less(v, &start) >= 0 && numeric_less(v, &end) <= 0 {
                                return Ok((true, boost));
                            }
                        }
                        return Ok((false, 0.0));
                    }
                }
                let parsed = parse_term_value(&ftype, &def, &val)
                    .map_err(|_| typed_value_error(self.idx, &ftype, &val))?;
                for v in &vals {
                    for p in &parsed {
                        if numeric_equal(v, p) {
                            return Ok((true, boost));
                        }
                    }
                }
                Ok((false, 0.0))
            }
            "boolean" => {
                if matches!(&val, Value::String(s) if s.is_empty()) {
                    return Err(typed_value_error(self.idx, &ftype, &val));
                }
                let parsed = match parse_term_value(&ftype, &def, &val) {
                    Ok(p) => p,
                    Err(_) => return Err(typed_value_error(self.idx, &ftype, &val)),
                };
                let want = parsed[0].as_bool().unwrap_or(false);
                for v in &vals {
                    if let Value::Bool(b) = v {
                        if *b == want {
                            return Ok((true, boost));
                        }
                    }
                }
                Ok((false, 0.0))
            }
            _ => {
                let parsed = parse_term_value(&ftype, &def, &val)
                    .map_err(|_| typed_value_error(self.idx, &ftype, &val))?;
                for v in &vals {
                    for p in &parsed {
                        if numeric_term_equal(&ftype, v, p) {
                            return Ok((true, boost));
                        }
                        if fuzz > 0 {
                            let vs = value_scalar_string(v).unwrap_or_default();
                            let ps = value_scalar_string(p).unwrap_or_default();
                            if levenshtein(&vs, &ps) <= fuzz {
                                return Ok((true, boost));
                            }
                        }
                    }
                }
                Ok((false, 0.0))
            }
        }
    }

    fn term_range(
        &self,
        def: &Map<String, Value>,
        ftype: &str,
        val: &Value,
        vals: &[Value],
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let parsed = parse_term_value(ftype, def, val)?;
        for v in vals {
            if let Value::Object(rng) = v {
                if in_range_field(rng, &parsed[0]) {
                    return Ok((true, boost));
                }
            }
        }
        Ok((false, 0.0))
    }

    pub fn eval_terms(
        &self,
        field: &str,
        raw: &Map<String, Value>,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let mut boost = boost;
        let list_raw = match raw.get(field) {
            Some(l) => l.clone(),
            None => {
                return Err(ApiError::parsing(&format!(
                    "[{}] query requires a field term to contain a value",
                    field
                )))
            }
        };
        if raw.contains_key("case_insensitive") {
            return Err(ApiError::parsing(
                "[terms] query does not support [case_insensitive]",
            ));
        }
        if let Some(b) = raw.get("boost").and_then(to_f64) {
            boost *= b;
        }
        let list = match list_raw.as_array() {
            Some(l) => l,
            None => {
                if list_raw.get("index").is_some() && list_raw.get("id").is_some() {
                    return Ok((false, 0.0));
                }
                return Err(ApiError::parsing(&format!(
                    "[terms] query does not support [{}]",
                    field
                )));
            }
        };
        if let Some(v) = find_setting(&self.idx.settings, "max_terms_count") {
            if let Some(max) = settings_value_int(v) {
                if list.len() as i64 > max {
                    return Err(shard_query_error(
                        "query_shard_exception",
                        &format!(
                            "The number of terms [{}] used in the Terms Query request has exceeded the allowed maximum of [{}]",
                            list.len(),
                            max
                        ),
                    ));
                }
            }
        }
        let def = mapping_field_def(self.idx, field).cloned().unwrap_or_default();
        let ftype = def
            .get("type")
            .and_then(|t| t.as_str())
            .unwrap_or("")
            .to_string();
        let (vals, present) = self.values(field);
        if !present {
            return Ok((false, 0.0));
        }
        for item in list {
            let mut matched = false;
            if item.is_object() {
                return Err(ApiError::parsing("[terms] query does not support map values"));
            }
            if matches!(
                ftype.as_str(),
                "integer" | "long" | "short" | "byte" | "unsigned_long"
            ) {
                if let Some(f) = item.as_f64() {
                    if f.fract() != 0.0 {
                        continue;
                    }
                }
            }
            match ftype.as_str() {
                "text" | "match_only_text" | "search_as_you_type" => {
                    let term = value_scalar_string(item).unwrap_or_default();
                    for v in &vals {
                        let s = value_scalar_string(v).unwrap_or_default();
                        for tok in analyze(&s) {
                            if tok == term {
                                matched = true;
                                break;
                            }
                        }
                        if matched {
                            break;
                        }
                    }
                }
                "keyword" | "constant_keyword" | "wildcard" | "flat_object" | "binary" | "" => {
                    let norm_item = crate::mapping::fields::normalize_query_value(self.idx, field, item);
                    let term = value_scalar_string(&norm_item).unwrap_or_default();
                    for v in &vals {
                        if value_scalar_string(v).unwrap_or_default() == term {
                            matched = true;
                            break;
                        }
                    }
                }
                _ => {
                    let parsed = parse_term_value(&ftype, &def, item)?;
                    for v in &vals {
                        if let Value::Object(rng) = v {
                            if in_range_field(rng, &parsed[0]) {
                                matched = true;
                                break;
                            }
                            continue;
                        }
                        if let Value::String(s) = v {
                            if ftype == "ip" {
                                let ps = value_scalar_string(&parsed[0]).unwrap_or_default();
                                if ip_contains(s, &ps) {
                                    matched = true;
                                    break;
                                }
                                continue;
                            }
                        }
                        if numeric_term_equal(&ftype, v, &parsed[0]) {
                            matched = true;
                            break;
                        }
                    }
                }
            }
            if matched {
                return Ok((true, boost));
            }
        }
        Ok((false, 0.0))
    }

    pub fn eval_ids(
        &self,
        raw: &Map<String, Value>,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let mut boost = boost;
        if let Some(b) = raw.get("boost").and_then(to_f64) {
            boost *= b;
        }
        let raw_vals = match raw.get("values") {
            Some(v) => v,
            None => return Err(ApiError::parsing("[ids] requires a 'values' element")),
        };
        let list: Vec<Value> = match raw_vals {
            Value::Array(a) => a.clone(),
            Value::String(s) => vec![Value::String(s.clone())],
            Value::Number(n) => vec![Value::String(n.to_string())],
            _ => return Err(ApiError::parsing("[ids] 'values' must be an array")),
        };
        for item in &list {
            let s = value_scalar_string(item).unwrap_or_default();
            if s == self.id {
                return Ok((true, boost));
            }
        }
        Ok((false, 0.0))
    }

    // -----------------------------------------------------------------------
    // range query
    // -----------------------------------------------------------------------

    pub fn eval_range(
        &self,
        field: &str,
        cond: &Map<String, Value>,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let prep = self.range_prep(field, cond);
        if prep.ftype == "wildcard" {
            return Err(shard_query_error(
                "query_shard_exception",
                "failed to create query: TODO",
            ));
        }
        let (vals, present) = self.values(field);
        if !present {
            return Ok((false, 0.0));
        }
        self.range_on_values(&prep, &vals, boost)
    }

    /// `range` on the (present) values of a document.
    pub(crate) fn range_on_values(&self, prep: &RangePrep, vals: &[Value], boost: f64) -> Result<(bool, f64), ApiError> {
        let ftype = &prep.ftype;
        let def = &prep.def;
        let mut boost = boost;
        let relation = &prep.relation;
        if let Some(b) = prep.boost {
            boost *= b;
        }
        let (lower, upper) = (&prep.lower, &prep.upper);
        let (q_lower, q_upper) = prep.bounds.clone()?;
        let is_range_field = matches!(
            ftype.as_str(),
            "integer_range" | "long_range" | "float_range" | "double_range" | "date_range"
                | "ip_range"
        );
        if is_range_field {
            for v in vals {
                if let Value::Object(rng) = v {
                    let mut stored = rng.clone();
                    if ftype == "date_range" {
                        for key in ["gte", "gt", "lte", "lt"] {
                            if let Some(b) = rng.get(key).cloned() {
                                if let Ok(parsed) =
                                    parse_query_date(&def, &b, "", false)
                                {
                                    stored.insert(key.to_string(), parsed);
                                }
                            }
                        }
                    }
                    if range_relation(
                        &relation,
                        q_lower.as_ref().unwrap_or(&Value::Null),
                        q_upper.as_ref().unwrap_or(&Value::Null),
                        q_lower.is_some(),
                        q_upper.is_some(),
                        lower.as_ref().map(|(_, i)| *i).unwrap_or(true),
                        upper.as_ref().map(|(_, i)| *i).unwrap_or(true),
                        &stored,
                    ) {
                        return Ok((true, boost));
                    }
                }
            }
            return Ok((false, 0.0));
        }
        for v in vals {
            if let Value::Object(rng) = v {
                if let Some(q) = &q_lower {
                    if !in_range_field(rng, q) {
                        continue;
                    }
                }
                if let Some(q) = &q_upper {
                    if !in_range_field(rng, q) {
                        continue;
                    }
                }
                return Ok((true, boost));
            }
            // numbers against numeric bounds: `numeric_less` on parsed parts
            if let (Value::Number(n), Some(pl), Some(pu)) = (v, &prep.lower_parts, &prep.upper_parts) {
                let x = NumParts::of(n);
                let ok_lower = match (lower, pl) {
                    (Some((_, inclusive)), Some(b)) => {
                        let c = x.cmp(b);
                        !((*inclusive && c < 0) || (!*inclusive && c <= 0))
                    }
                    _ => true,
                };
                let ok = ok_lower
                    && match (upper, pu) {
                        (Some((_, inclusive)), Some(b)) => {
                            let c = x.cmp(b);
                            !((*inclusive && c > 0) || (!*inclusive && c >= 0))
                        }
                        _ => true,
                    };
                if ok {
                    return Ok((true, boost));
                }
                continue;
            }
            let candidates: Vec<Value> = if ftype == "text" || ftype == "match_only_text" {
                analyze(&value_to_string(v).unwrap_or_default())
                    .into_iter()
                    .map(Value::String)
                    .collect()
            } else {
                vec![v.clone()]
            };
            for cand in &candidates {
                let mut ok = true;
                if let Some((_, inclusive)) = &lower {
                    let bv = q_lower.as_ref().unwrap();
                    let cmp = self.range_cmp(&ftype, cand, bv);
                    if (*inclusive && cmp < 0) || (!*inclusive && cmp <= 0) {
                        ok = false;
                    }
                }
                if ok {
                    if let Some((_, inclusive)) = &upper {
                        let bv = q_upper.as_ref().unwrap();
                        let cmp = self.range_cmp(&ftype, cand, bv);
                        if (*inclusive && cmp > 0) || (!*inclusive && cmp >= 0) {
                            ok = false;
                        }
                    }
                }
                if ok {
                    return Ok((true, boost));
                }
            }
        }
        Ok((false, 0.0))
    }

    /// The document-independent part of a `range` query (bounds parsed once
    /// per request, not per document; see [`RANGE_PREPS`]).
    pub(crate) fn range_prep(&self, field: &str, cond: &Map<String, Value>) -> std::rc::Rc<RangePrep> {
        let key = (request_epoch(), self.idx.mappings.generation(), self.idx.settings.generation());
        if key.0 == 0 {
            // outside a request (background tasks): no memo
            return std::rc::Rc::new(self.build_range_prep(field, cond));
        }
        if let Some(p) = RANGE_PREPS.with(|c| {
            c.borrow().iter().find(|(k, f, m, _)| *k == key && f == field && m == cond).map(|e| e.3.clone())
        }) {
            return p;
        }
        let p = std::rc::Rc::new(self.build_range_prep(field, cond));
        RANGE_PREPS.with(|c| {
            let mut c = c.borrow_mut();
            if c.len() >= 16 {
                c.remove(0);
            }
            c.push((key, field.to_string(), cond.clone(), p.clone()));
        });
        p
    }

    fn build_range_prep(&self, field: &str, cond: &Map<String, Value>) -> RangePrep {
        let mut def = mapping_field_def(self.idx, field).cloned().unwrap_or_default();
        if let Some(f) = cond.get("format").and_then(|v| v.as_str()) {
            def.insert("format".to_string(), Value::String(f.to_string()));
        }
        let ftype = def
            .get("type")
            .and_then(|t| t.as_str())
            .unwrap_or("")
            .to_string();
        let relation = cond
            .get("relation")
            .and_then(|r| r.as_str())
            .unwrap_or("")
            .to_string();
        let time_zone = cond
            .get("time_zone")
            .and_then(|r| r.as_str())
            .unwrap_or("")
            .to_string();
        let boost = cond.get("boost").and_then(to_f64);
        let parse_bound = |v: &Value, round_up: bool| -> Result<Value, ApiError> {
            let res = match ftype.as_str() {
                "date" | "date_nanos" | "date_range" => {
                    parse_query_date(&def, v, &time_zone, round_up)
                }
                "ip" | "ip_range" => {
                    if v.is_object() {
                        return Ok(v.clone());
                    }
                    let ctx = IndexCtx::query_ctx();
                    ctx.parse_ip_value(field, v)
                }
                "integer" | "long" | "short" | "byte" | "unsigned_long" | "integer_range"
                | "long_range" | "float" | "double" | "half_float" | "scaled_float"
                | "float_range" | "double_range" | "token_count" => {
                    let base = ftype.trim_end_matches("_range");
                    let ctx = IndexCtx::query_ctx();
                    if is_integer_kind(base) {
                        if v.is_number() {
                            Ok(v.clone())
                        } else {
                            ctx.parse_int_value(field, base, &def, v)
                        }
                    } else if matches!(base, "float" | "double" | "half_float" | "scaled_float") {
                        let raw = match v {
                            Value::Number(n) => n.as_f64(),
                            Value::String(s) => s.trim().parse::<f64>().ok(),
                            _ => None,
                        };
                        match raw {
                            Some(f) if base == "float" => Ok(Value::Number(
                                Number::from_f64(f as f32 as f64).unwrap(),
                            )),
                            Some(f) => Ok(Value::Number(
                                Number::from_f64(f).unwrap_or_else(|| Number::from(0)),
                            )),
                            None => Err(typed_value_error(self.idx, &ftype, v)),
                        }
                    } else {
                        ctx.parse_float_value(field, base, &def, v)
                    }
                }
                "keyword" => Ok(crate::mapping::fields::normalize_query_value(self.idx, field, v)),
                _ => Ok(v.clone()),
            };
            res.map_err(|_| typed_value_error(self.idx, &ftype, v))
        };
        let lower = cond
            .get("gte")
            .filter(|v| !v.is_null())
            .map(|v| (v.clone(), true))
            .or_else(|| {
                cond.get("gt")
                    .filter(|v| !v.is_null())
                    .map(|v| (v.clone(), false))
            })
            .or_else(|| {
                cond.get("from").filter(|v| !v.is_null()).map(|v| {
                    (
                        v.clone(),
                        cond.get("include_lower")
                            .and_then(|b| b.as_bool())
                            .unwrap_or(true),
                    )
                })
            });
        let upper = cond
            .get("lte")
            .filter(|v| !v.is_null())
            .map(|v| (v.clone(), true))
            .or_else(|| {
                cond.get("lt")
                    .filter(|v| !v.is_null())
                    .map(|v| (v.clone(), false))
            })
            .or_else(|| {
                cond.get("to").filter(|v| !v.is_null()).map(|v| {
                    (
                        v.clone(),
                        cond.get("include_upper")
                            .and_then(|b| b.as_bool())
                            .unwrap_or(true),
                    )
                })
            });
        let bounds = (|| -> Result<(Option<Value>, Option<Value>), ApiError> {
            let q_lower = match &lower {
                Some((v, inclusive)) => Some(parse_bound(v, !inclusive)?),
                None => None,
            };
            let q_upper = match &upper {
                Some((v, inclusive)) => Some(parse_bound(v, *inclusive)?),
                None => None,
            };
            Ok((q_lower, q_upper))
        })();
        // numeric bounds pre-parsed for `range_cmp` on numbers (it calls
        // `numeric_less` for every type but these)
        let numeric_cmp = !matches!(ftype.as_str(), "ip" | "text" | "keyword" | "match_only_text" | "wildcard" | "")
            && !ftype.ends_with("_range");
        let parts = |b: &Option<Value>| -> Option<Option<NumParts>> {
            match b {
                None => Some(None),
                Some(Value::Number(n)) => Some(Some(NumParts::of(n))),
                Some(_) => None,
            }
        };
        let (lower_parts, upper_parts) = match &bounds {
            Ok((l, u)) if numeric_cmp => (parts(l), parts(u)),
            _ => (None, None),
        };
        RangePrep { def, ftype, relation, boost, lower, upper, bounds, lower_parts, upper_parts }
    }

    fn range_cmp(&self, ftype: &str, v: &Value, bv: &Value) -> i32 {
        if ftype == "ip" {
            let vs = value_to_string(v).unwrap_or_default();
            let bs = value_to_string(bv).unwrap_or_default();
            compare_ip_literal(&vs, &bs)
        } else if ftype == "text"
            || ftype == "keyword"
            || ftype == "match_only_text"
            || ftype == "wildcard"
            || ftype.is_empty()
        {
            let vs = value_to_string(v).unwrap_or_default();
            let bs = value_to_string(bv).unwrap_or_default();
            match vs.cmp(&bs) {
                std::cmp::Ordering::Less => -1,
                std::cmp::Ordering::Equal => 0,
                std::cmp::Ordering::Greater => 1,
            }
        } else {
            numeric_less(v, bv)
        }
    }

    // -----------------------------------------------------------------------
    // exists / prefix / wildcard / regexp / fuzzy
    // -----------------------------------------------------------------------

    pub fn eval_exists(&self, raw: &Map<String, Value>) -> Result<(bool, f64), ApiError> {
        let field = raw
            .get("field")
            .and_then(value_to_string)
            .unwrap_or_default();
        if field.is_empty() {
            return Err(ApiError::parsing("[exists] query requires 'field'"));
        }
        let boost = raw.get("boost").and_then(to_f64).unwrap_or(1.0);
        let derived_field = self
            .idx
            .mappings
            .get("derived")
            .and_then(|d| d.as_object())
            .map(|d| d.contains_key(&field))
            .unwrap_or(false);
        if let Some(def) = mapping_field_def(self.idx, &field) {
            if derived_field || def.get("type").and_then(|v| v.as_str()) == Some("derived") {
                return Err(shard_query_error(
                    "illegal_argument_exception",
                    &format!(
                        "failed to create query: Field [{}] of type [derived] does not support exist queries",
                        field
                    ),
                ));
            }
            if def.get("index").and_then(|v| v.as_bool()) == Some(false)
                && def.get("doc_values").and_then(|v| v.as_bool()) == Some(false)
            {
                return Ok((false, 0.0));
            }
            if def.get("type").and_then(|v| v.as_str()) == Some("binary")
                && def.get("doc_values").and_then(|v| v.as_bool()) != Some(true)
            {
                return Ok((false, 0.0));
            }
        }
        if field.contains('*') || field.contains('?') {
            let re = wildcard_regex(&field);
            if let Some(dv) = self.raw_values() {
                for (path, vals) in dv {
                    if re.is_match(path) && vals.as_array().is_none_or(|a| !a.is_empty()) {
                        return Ok((true, boost));
                    }
                }
            }
            for path in object_paths(self.idx) {
                if re.is_match(&path) && self.has_field(&path) {
                    return Ok((true, boost));
                }
            }
            return Ok((false, 0.0));
        }
        if self.has_field(&field) {
            return Ok((true, boost));
        }
        Ok((false, 0.0))
    }

    pub fn eval_prefix(
        &self,
        field: &str,
        raw: &Value,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let mut val = raw.clone();
        let mut boost = boost;
        let mut case_insensitive = false;
        if let Some(m) = raw.as_object() {
            if let Some(v) = m.get("value") {
                val = v.clone();
            }
            if let Some(b) = m.get("boost").and_then(to_f64) {
                boost *= b;
            }
            if let Some(ci) = m.get("case_insensitive").and_then(|v| v.as_bool()) {
                case_insensitive = ci;
            }
        }
        let nval = crate::mapping::fields::normalize_query_value(self.idx, field, &val);
        let prefix = match value_scalar_string(&nval) {
            Some(p) => {
                if case_insensitive {
                    p.to_ascii_lowercase()
                } else {
                    p
                }
            }
            None => return Ok((false, 0.0)),
        };
        let def = mapping_field_def(self.idx, field).cloned().unwrap_or_default();
        let ftype = def
            .get("type")
            .and_then(|t| t.as_str())
            .unwrap_or("")
            .to_string();
        if !ftype.is_empty()
            && ftype != "text"
            && ftype != "keyword"
            && ftype != "constant_keyword"
            && ftype != "wildcard"
            && ftype != "match_only_text"
            && ftype != "search_as_you_type"
            && ftype != "flat_object"
        {
            return Err(multiterm_type_error("prefix", field, &ftype));
        }
        let (vals, present) = self.values(field);
        if !present {
            return Ok((false, 0.0));
        }
        for v in &vals {
            let s = value_scalar_string(v).unwrap_or_default();
            if ftype == "text" || ftype == "match_only_text" || ftype == "search_as_you_type" {
                for tok in analyze(&s) {
                    let have = if case_insensitive {
                        tok.to_ascii_lowercase()
                    } else {
                        tok
                    };
                    if have.starts_with(&prefix) {
                        return Ok((true, boost));
                    }
                }
            } else {
                let have = if case_insensitive {
                    s.to_ascii_lowercase()
                } else {
                    s
                };
                if have.starts_with(&prefix) {
                    return Ok((true, boost));
                }
            }
        }
        Ok((false, 0.0))
    }

    pub fn eval_wildcard(
        &self,
        field: &str,
        raw: &Value,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let mut val = raw.clone();
        let mut boost = boost;
        let mut case_insensitive = false;
        if let Some(m) = raw.as_object() {
            if let Some(v) = m.get("value").or_else(|| m.get("wildcard")) {
                val = v.clone();
            }
            if let Some(b) = m.get("boost").and_then(to_f64) {
                boost *= b;
            }
            if let Some(ci) = m.get("case_insensitive").and_then(|v| v.as_bool()) {
                case_insensitive = ci;
            }
        }
        let nval = crate::mapping::fields::normalize_query_value(self.idx, field, &val);
        let pattern = match value_scalar_string(&nval) {
            Some(p) => {
                if case_insensitive {
                    p.to_ascii_lowercase()
                } else {
                    p
                }
            }
            None => return Ok((false, 0.0)),
        };
        let re = wildcard_regex(&pattern);
        let def = mapping_field_def(self.idx, field).cloned().unwrap_or_default();
        let ftype = def
            .get("type")
            .and_then(|t| t.as_str())
            .unwrap_or("")
            .to_string();
        if !ftype.is_empty()
            && ftype != "text"
            && ftype != "keyword"
            && ftype != "constant_keyword"
            && ftype != "wildcard"
            && ftype != "match_only_text"
            && ftype != "search_as_you_type"
            && ftype != "flat_object"
        {
            return Err(multiterm_type_error("wildcard", field, &ftype));
        }
        let (vals, present) = self.values(field);
        if !present {
            return Ok((false, 0.0));
        }
        for v in &vals {
            let s = value_scalar_string(v).unwrap_or_default();
            let candidates: Vec<String> =
                if ftype == "text" || ftype == "match_only_text" || ftype == "search_as_you_type" {
                    analyze(&s)
                } else {
                    vec![s]
                };
            for cand in candidates {
                let have = if case_insensitive {
                    cand.to_ascii_lowercase()
                } else {
                    cand
                };
                if re.is_match(&have) {
                    return Ok((true, boost));
                }
            }
        }
        Ok((false, 0.0))
    }

    pub fn eval_regexp(
        &self,
        field: &str,
        raw: &Value,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let mut val = raw.clone();
        let mut boost = boost;
        if let Some(m) = raw.as_object() {
            if let Some(v) = m.get("value") {
                val = v.clone();
            }
            if let Some(b) = m.get("boost").and_then(to_f64) {
                boost *= b;
            }
            if let Some(states) = m.get("max_determinized_states").and_then(to_f64) {
                if states <= 10.0 {
                    let reason = "failed to create query: [regexp] parsing failed. would require more than 10 effort";
                    let mut e = ApiError::new("search_phase_execution_exception", reason, 400);
                    e.root_cause = Some(Box::new(ApiError::new("query_shard_exception", reason, 400)));
                    return Err(e);
                }
            }
        }
        let mut flags = "ALL".to_string();
        let mut case_insensitive = false;
        if let Some(m) = raw.as_object() {
            if let Some(f) = m.get("flags").and_then(|v| v.as_str()) {
                flags = f.to_uppercase();
            }
            if let Some(ci) = m.get("case_insensitive").and_then(|v| v.as_bool()) {
                case_insensitive = ci;
            }
        }
        let mut pattern = match value_scalar_string(&val) {
            Some(p) => p,
            None => return Ok((false, 0.0)),
        };
        if case_insensitive {
            pattern = pattern.to_ascii_lowercase();
        }
        let complement = flags.contains("COMPLEMENT")
            && pattern.starts_with("~(")
            && pattern.ends_with(')');
        if complement {
            pattern = pattern[2..pattern.len() - 1].to_string();
        }
        let use_at = flags.contains("ANYSTRING") || (flags.contains("ALL") && !flags.contains("NONE"));
        let use_interval = flags.contains("INTERVAL") || (flags.contains("ALL") && !flags.contains("NONE"));
        if use_at {
            pattern = replace_unescaped_at(&pattern);
        }
        if use_interval {
            pattern = expand_intervals(&pattern);
        }
        let parts: Vec<&str> = if flags.contains("INTERSECTION") {
            pattern.split('&').collect()
        } else {
            vec![pattern.as_str()]
        };
        let mut regexes = Vec::new();
        for part in parts {
            let whole = format!("^(?:{})$", part);
            match search_regex(&whole) {
                Ok(r) => regexes.push(r),
                Err(_) => {
                    let msg = "unexpected end-of-string";
                    let mut e = ApiError::new(
                        "search_phase_execution_exception",
                        &format!("failed to create query: {}", msg),
                        400,
                    );
                    e.root_cause = Some(Box::new(ApiError::new("query_shard_exception", msg, 400)));
                    return Err(e);
                }
            }
        }
        let def = mapping_field_def(self.idx, field).cloned().unwrap_or_default();
        let ftype = def
            .get("type")
            .and_then(|t| t.as_str())
            .unwrap_or("")
            .to_string();
        if !ftype.is_empty()
            && ftype != "text"
            && ftype != "keyword"
            && ftype != "constant_keyword"
            && ftype != "wildcard"
            && ftype != "match_only_text"
            && ftype != "search_as_you_type"
            && ftype != "flat_object"
        {
            return Err(multiterm_type_error("regexp", field, &ftype));
        }
        let (vals, present) = self.values(field);
        if !present {
            return Ok((false, 0.0));
        }
        for v in &vals {
            let s = value_scalar_string(v).unwrap_or_default();
            let candidates: Vec<String> = if ftype == "text" || ftype == "match_only_text" {
                analyze(&s)
            } else {
                vec![s]
            };
            for cand in candidates {
                let have = if case_insensitive {
                    cand.to_ascii_lowercase()
                } else {
                    cand
                };
                let mut hit = regexes.iter().all(|re| re.is_match(&have));
                if complement {
                    hit = !hit;
                }
                if hit {
                    return Ok((true, boost));
                }
            }
        }
        Ok((false, 0.0))
    }

    pub fn eval_fuzzy(
        &self,
        field: &str,
        raw: &Value,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let owned;
        let m = if let Some(m) = raw.as_object() {
            m
        } else {
            let mut mm = Map::new();
            mm.insert("value".to_string(), raw.clone());
            owned = mm;
            &owned
        };
        let val = match m.get("value") {
            Some(v) => v,
            None => return Err(ApiError::parsing("[fuzzy] query requires 'value'")),
        };
        let mut boost = boost;
        if let Some(b) = m.get("boost").and_then(to_f64) {
            boost *= b;
        }
        let term = value_scalar_string(val).unwrap_or_default();
        let mut fuzz = auto_fuzziness(&term);
        if let Some(f) = m.get("fuzziness") {
            if let Some(n) = fuzziness_value(f, &term) {
                fuzz = n;
            }
        }
        let prefix_length = m.get("prefix_length").and_then(to_f64).unwrap_or(0.0) as usize;
        let max_expansions = m.get("max_expansions").and_then(to_f64).unwrap_or(0.0) as usize;
        let transpositions = m
            .get("transpositions")
            .and_then(|v| v.as_bool())
            .unwrap_or(true);
        let def = mapping_field_def(self.idx, field).cloned().unwrap_or_default();
        let ftype = def
            .get("type")
            .and_then(|t| t.as_str())
            .unwrap_or("")
            .to_string();
        if ftype == "wildcard" {
            return Err(shard_query_error(
                "query_shard_exception",
                &format!(
                    "failed to create query: Can only use fuzzy queries on keyword and text fields - not on [{}] which is of type [wildcard]",
                    field
                ),
            ));
        }
        if !ftype.is_empty()
            && ftype != "text"
            && ftype != "keyword"
            && ftype != "constant_keyword"
            && ftype != "match_only_text"
            && ftype != "search_as_you_type"
            && ftype != "flat_object"
        {
            return Err(multiterm_type_error("fuzzy", field, &ftype));
        }
        let (vals, present) = self.values(field);
        if !present {
            return Ok((false, 0.0));
        }
        let mut allowed: Option<std::collections::HashSet<String>> = None;
        if max_expansions > 0 {
            let mut all_terms: Vec<String> = Vec::new();
            for id in &self.idx.order {
                if let Some(dv) = self.idx.doc_values.get(id) {
                    if let Some(raw) = dv.get(&resolve_alias_field(self.idx, field)) {
                        for v in array_values(raw) {
                            let s = value_scalar_string(&v).unwrap_or_default();
                            if ftype == "text" || ftype == "match_only_text" {
                                all_terms.extend(analyze(&s));
                            } else {
                                all_terms.push(s);
                            }
                        }
                    }
                }
            }
            all_terms.sort();
            all_terms.dedup();
            let chosen: std::collections::HashSet<String> = all_terms
                .into_iter()
                .filter(|cand| {
                    cand != &term
                        && cand.len() > prefix_length
                        && term.len() > prefix_length
                        && cand.as_bytes()[..prefix_length] == term.as_bytes()[..prefix_length]
                        && fuzzy_token_match(&term, cand, fuzz, prefix_length, transpositions)
                })
                .take(max_expansions)
                .collect();
            allowed = Some(chosen);
        }
        let mut matched = 0usize;
        for v in &vals {
            let s = value_scalar_string(v).unwrap_or_default();
            let candidates: Vec<String> = if ftype == "text" || ftype == "match_only_text" {
                analyze(&s)
            } else {
                vec![s]
            };
            for cand in candidates {
                if cand == term {
                    return Ok((true, boost * 2.0));
                }
                if cand.len() <= prefix_length || term.len() <= prefix_length {
                    continue;
                }
                if cand.as_bytes()[..prefix_length] != term.as_bytes()[..prefix_length] {
                    continue;
                }
                let is_match = if let Some(ref set) = allowed {
                    set.contains(&cand)
                } else {
                    fuzzy_token_match(&term, &cand, fuzz, prefix_length, transpositions)
                };
                if is_match {
                    if max_expansions > 0 && matched >= max_expansions {
                        continue;
                    }
                    matched += 1;
                    return Ok((true, boost));
                }
            }
        }
        Ok((false, 0.0))
    }

    // -----------------------------------------------------------------------
    // full text
    // -----------------------------------------------------------------------

    pub fn field_tokens(&self, field: &str) -> (Vec<String>, bool) {
        let (vals, present) = self.values(field);
        if !present {
            return (Vec::new(), false);
        }
        let mut out = Vec::new();
        for v in &vals {
            if let Some(s) = value_scalar_string(v) {
                out.extend(analyze(&s));
            }
        }
        (out, true)
    }

    pub fn field_strings(&self, field: &str) -> (Vec<String>, bool) {
        let (vals, present) = self.values(field);
        if !present {
            return (Vec::new(), false);
        }
        let mut out = Vec::new();
        for v in &vals {
            if let Some(s) = value_scalar_string(v) {
                out.push(s);
            }
        }
        (out, true)
    }

    pub fn analyzer_name(&self, field: &str, opts: Option<&Map<String, Value>>) -> String {
        if let Some(m) = opts {
            if let Some(a) = m.get("analyzer").and_then(|a| a.as_str()) {
                if !a.is_empty() {
                    return a.to_string();
                }
            }
        }
        if let Some(def) = mapping_field_def(self.idx, field) {
            if let Some(a) = def.get("search_analyzer").and_then(|a| a.as_str()) {
                if !a.is_empty() {
                    return a.to_string();
                }
            }
            if let Some(a) = def.get("analyzer").and_then(|a| a.as_str()) {
                if !a.is_empty() {
                    return a.to_string();
                }
            }
        }
        String::new()
    }

    /// Query-time terms (see crate::search::analyzed).
    pub fn analyze_field(&self, field: &str, opts: Option<&Map<String, Value>>, text: &str) -> Vec<String> {
        self.query_tokens(field, opts, text)
    }

    /// Simple analysis by analyzer name, for analyzers the analysis module
    /// can't build.
    pub fn legacy_analyze(&self, a: &str, text: &str) -> Vec<String> {
        if a.is_empty() {
            return analyze(text);
        }
        let mut toks = analyze_with(&a, text);
        if a == "english" {
            toks = toks.into_iter().map(|t| english_stem(&t)).collect();
        }
        if self.analyzer_folds(&a) {
            toks = toks.into_iter().map(|t| asciifold(&t)).collect();
        }
        toks
    }

    fn analyzer_folds(&self, analyzer: &str) -> bool {
        let key = format!("analysis.analyzer.{}.filter", analyzer);
        match find_setting(&self.idx.settings, &key) {
            Some(Value::Array(a)) => a
                .iter()
                .any(|f| f.as_str() == Some("asciifolding")),
            Some(Value::String(s)) => s.contains("asciifolding"),
            _ => false,
        }
    }

    fn synonym_match(
        &self,
        field: &str,
        qtokens: &[String],
        auto_phrase: bool,
    ) -> Option<(bool, f64)> {
        // Synonym filters of analyzers the analysis module builds already
        // expand the query terms.
        if let crate::search::analyzed::FieldAnalyzer::Resolved(_) =
            *self.field_analyzer(field, None, crate::search::analyzed::Side::Search)
        {
            return None;
        }
        let groups = synonym_groups(self.idx, field);
        if groups.is_empty() {
            return None;
        }
        let mut matched: Vec<&Vec<Vec<String>>> = Vec::new();
        for g in &groups {
            if g.iter().any(|alt| alt.as_slice() == qtokens) {
                matched.push(g);
            }
        }
        if matched.is_empty() {
            return None;
        }
        let mut doc_tokens: Vec<String> = Vec::new();
        let mut doc_pos: Vec<(String, usize)> = Vec::new();
        for v in self.must_values(field) {
            let s = value_scalar_string(&v).unwrap_or_default();
            doc_tokens.extend(self.doc_tokens(field, &s));
            doc_pos.extend(self.doc_positions(field, &s));
        }
        if auto_phrase {
            for g in matched {
                for alt in g {
                    let ok = if alt.len() == 1 {
                        doc_tokens.iter().any(|t| t == &alt[0])
                    } else {
                        let q: Vec<(String, usize)> = alt
                            .iter()
                            .enumerate()
                            .map(|(i, t)| (t.clone(), i))
                            .collect();
                        phrase_positions_match(&q, &doc_pos, 0)
                    };
                    if ok {
                        return Some((true, 1.0));
                    }
                }
            }
        } else {
            let mut any: Vec<String> = Vec::new();
            for g in matched {
                for alt in g {
                    any.extend(alt.iter().cloned());
                }
            }
            if doc_tokens.iter().any(|t| any.contains(t)) {
                return Some((true, 1.0));
            }
        }
        Some((false, 0.0))
    }

    pub fn eval_match(
        &self,
        field: &str,
        raw: &Value,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let (text, opts) = query_text(raw);
        let mut boost = boost;
        if let Some(m) = opts {
            if let Some(b) = m.get("boost").and_then(to_f64) {
                boost *= b;
            }
        }
        let def = mapping_field_def(self.idx, field).cloned().unwrap_or_default();
        let ftype = def
            .get("type")
            .and_then(|t| t.as_str())
            .unwrap_or("")
            .to_string();
        let operator = opts
            .and_then(|m| m.get("operator"))
            .and_then(|o| o.as_str())
            .unwrap_or("or")
            .to_lowercase();
        let (vals, present) = self.values(field);
        if !present {
            let all = opts
                .and_then(|m| m.get("zero_terms_query"))
                .and_then(|v| v.as_str())
                .map(|v| v.eq_ignore_ascii_case("all"))
                .unwrap_or(false);
            if all && self.query_tokens(field, opts, &text).is_empty() {
                return Ok((true, boost));
            }
            return Ok((false, 0.0));
        }
        if is_eval_numeric_type(&ftype)
            || ftype == "boolean"
            || ftype == "date"
            || ftype == "date_nanos"
            || ftype == "ip"
        {
            let lenient = opts
                .and_then(|m| m.get("lenient"))
                .and_then(|v| v.as_bool())
                .unwrap_or(false);
            if opts.and_then(|m| m.get("fuzziness")).is_some() {
                let reason = format!(
                    "Can only use fuzzy queries on keyword and text fields - not on [{}] which is of type [{}]",
                    field, ftype
                );
                let mut e = ApiError::new("search_phase_execution_exception", "all shards failed", 400);
                e.root_cause = Some(Box::new(ApiError::new(
                    "query_shard_exception",
                    &reason,
                    400,
                )));
                return Err(e);
            }
            let parsed = match parse_term_value(&ftype, &def, &Value::String(text.clone())) {
                Ok(p) => p,
                Err(_) => {
                    if lenient {
                        return Ok((false, 0.0));
                    }
                    let (root_type, reason) = if ftype == "date" || ftype == "date_nanos" {
                        (
                            "parse_exception",
                            format!("failed to parse date field [{}]", text),
                        )
                    } else if ftype == "boolean" {
                        (
                            "query_shard_exception",
                            format!("Can't parse boolean value [{}]", text),
                        )
                    } else {
                        (
                            "query_shard_exception",
                            format!("number_format_exception: For input string: \"{}\"", text),
                        )
                    };
                    let mut e = ApiError::new("search_phase_execution_exception", "all shards failed", 400);
                    e.root_cause = Some(Box::new(ApiError::new(root_type, &reason, 400)));
                    return Err(e);
                }
            };
            for v in &vals {
                for p in &parsed {
                    if ftype == "ip" {
                        let s = value_to_string(v).unwrap_or_default();
                        let ps = value_to_string(p).unwrap_or_default();
                        if ip_contains(&s, &ps) {
                            return Ok((true, boost));
                        }
                        continue;
                    }
                    if numeric_equal(v, p) {
                        return Ok((true, boost));
                    }
                }
            }
            return Ok((false, 0.0));
        }
        if ftype == "keyword"
            || ftype == "constant_keyword"
            || ftype == "wildcard"
            || ftype == "flat_object"
            || (ftype.is_empty() && crate::mapping::fields::flat_object_root(self.idx, field).is_some())
        {
            let text = value_scalar_string(&crate::mapping::fields::normalize_query_value(
                self.idx,
                field,
                &Value::String(text.clone()),
            ))
            .unwrap_or_default();
            let split = def
                .get("split_queries_on_whitespace")
                .and_then(|v| v.as_bool())
                .unwrap_or(false);
            if split {
                let tokens: Vec<String> = text
                    .split_whitespace()
                    .map(|t| t.to_string())
                    .collect();
                if tokens.is_empty() {
                    return Ok((false, 0.0));
                }
                let required = if operator == "and" { tokens.len() } else { 1 };
                let mut matched = 0usize;
                for tok in &tokens {
                    let norm = value_scalar_string(&crate::mapping::fields::normalize_query_value(
                        self.idx,
                        field,
                        &Value::String(tok.clone()),
                    ))
                    .unwrap_or_default();
                    if vals
                        .iter()
                        .any(|v| value_scalar_string(v).unwrap_or_default() == norm)
                    {
                        matched += 1;
                    }
                }
                if matched >= required {
                    return Ok((true, boost));
                }
                return Ok((false, 0.0));
            }
            for v in &vals {
                let s = value_scalar_string(v).unwrap_or_default();
                if s == text {
                    return Ok((true, boost));
                }
            }
            return Ok((false, 0.0));
        }
        let qtokens = self.query_tokens(field, opts, &text);
        if qtokens.is_empty() {
            let all = opts
                .and_then(|m| m.get("zero_terms_query"))
                .and_then(|v| v.as_str())
                .map(|v| v.eq_ignore_ascii_case("all"))
                .unwrap_or(false);
            if all {
                return Ok((true, boost));
            }
            return Ok((false, 0.0));
        }
        let auto_syn = opts
            .and_then(|m| m.get("auto_generate_synonyms_phrase_query"))
            .and_then(|v| v.as_bool())
            .unwrap_or(true);
        if let Some(r) = self.synonym_match(field, &qtokens, auto_syn) {
            return Ok(r);
        }
        if let Some(m) = self.graph_match(field, opts, &text, operator == "and", auto_syn) {
            return Ok(if m { (true, boost) } else { (false, 0.0) });
        }
        let fuzz_spec = opts.and_then(|m| m.get("fuzziness"));
        let mut fuzz = Fuzz::None;
        if let Some(spec) = fuzz_spec {
            match parse_fuzziness(spec) {
                Ok(n) => fuzz = n,
                Err(bad) => {
                    return Err(ApiError::new(
                        "illegal_argument_exception",
                        &format!("Invalid fuzziness value: {}", bad),
                        400,
                    ));
                }
            }
        }
        let prefix_length = opts
            .and_then(|m| m.get("prefix_length"))
            .and_then(|v| to_f64(v))
            .unwrap_or(0.0) as usize;
        let transpositions = opts
            .and_then(|m| m.get("fuzzy_transpositions"))
            .and_then(|v| v.as_bool())
            .unwrap_or(true);
        let mut required = 1usize;
        if qtokens.len() > 1 {
            if let Some(spec) = opts.and_then(|m| m.get("minimum_should_match")) {
                match minimum_should_match_checked(spec, qtokens.len()) {
                    Ok(n) => required = n,
                    Err(bad) => {
                        let reason = format!("failed to create query: For input string: \"{}\"", bad);
                        let mut e = ApiError::new("search_phase_execution_exception", &reason, 400);
                        e.root_cause = Some(Box::new(ApiError::new(
                            "query_shard_exception",
                            &reason,
                            400,
                        )));
                        return Err(e);
                    }
                }
            } else if operator == "and" {
                required = qtokens.len();
            }
        }
        let doc_tokens = |s: &str| -> Vec<String> { self.doc_tokens(field, s) };
        // From the inverted index when it has this document (exact frequencies
        // and statistics; fuzzy matching needs the document's tokens).
        let indexed = if matches!(fuzz, Fuzz::None) && self.vals.is_none() {
            crate::search::index::match_stats(self.idx, field, &self.id, &qtokens)
        } else {
            None
        };
        if let Some(st) = indexed {
            if crate::search::index::verify() {
                self.verify_match_stats(field, &qtokens, &vals, &st);
            }
            return Ok(score_match(&def, &ftype, &qtokens, required, boost, &st));
        }
        let mut cur_tokens: Vec<String> = Vec::new();
        for v in &vals {
            let s = value_scalar_string(v).unwrap_or_default();
            cur_tokens.extend(doc_tokens(&s));
        }
        let dl = cur_tokens.len() as f64;
        // Corpus statistics are the same for every document of one search, so they
        // are computed once per index state instead of once per scored document.
        let stats_key = if self.idx.uuid.is_empty() {
            None
        } else {
            Some(format!(
                "{}\u{1}{}\u{1}{}\u{1}{}\u{1}{}\u{1}{}\u{1}{}\u{1}{}",
                self.idx.uuid,
                self.idx.index_total,
                self.idx.delete_total,
                self.idx.mapping_version,
                self.idx.docs.len(),
                serde_json::to_string(&self.idx.settings).unwrap_or_default(),
                field,
                qtokens.join("\u{2}")
            ))
        };
        let cached = stats_key
            .as_ref()
            .and_then(|k| MATCH_STATS.with(|c| c.borrow().get(k).cloned()));
        let (total_docs, total_len, dfs) = match cached {
            Some(st) => st,
            None => {
                let mut total_docs = 0usize;
                let mut total_len = 0usize;
                let mut dfs = vec![0usize; qtokens.len()];
                let rfield = resolve_alias_field(self.idx, field);
                for id in &self.idx.order {
                    let mut toks: Vec<String> = Vec::new();
                    if let Some(dv) = self.idx.doc_values.get(id) {
                        if let Some(raw) = dv.get(&rfield) {
                            for v in array_values(raw) {
                                let s = value_scalar_string(&v).unwrap_or_default();
                                toks.extend(doc_tokens(&s));
                            }
                        }
                    }
                    if toks.is_empty() {
                        continue;
                    }
                    total_docs += 1;
                    total_len += toks.len();
                    for (qi, qt) in qtokens.iter().enumerate() {
                        if toks.iter().any(|t| t == qt) {
                            dfs[qi] += 1;
                        }
                    }
                }
                if let Some(k) = stats_key {
                    MATCH_STATS.with(|c| {
                        let mut c = c.borrow_mut();
                        if c.len() > 256 {
                            c.clear();
                        }
                        c.insert(k, (total_docs, total_len, dfs.clone()));
                    });
                }
                (total_docs, total_len, dfs)
            }
        };
        let avgdl = if total_docs > 0 {
            total_len as f64 / total_docs as f64
        } else {
            1.0
        };
        let docs_only = def.get("index_options").and_then(|v| v.as_str()) == Some("docs");
        let norms_off = def.get("norms").and_then(|v| v.as_bool()) == Some(false);
        let mut matched = 0usize;
        let mut score = 0.0;
        for (qi, qt) in qtokens.iter().enumerate() {
            let edits = fuzz.edits_for(qt);
            let mut tf = cur_tokens
                .iter()
                .filter(|tok| {
                    *tok == qt
                        || (edits > 0
                            && fuzzy_token_match(qt, tok, edits, prefix_length, transpositions))
                })
                .count() as f64;
            if docs_only && tf > 0.0 {
                tf = 1.0;
            }
            if tf > 0.0 {
                matched += 1;
                let n = total_docs as f64;
                let df = dfs[qi] as f64;
                let idf = (1.0 + (n - df + 0.5) / (df + 0.5)).ln();
                let norm = if norms_off { 1.0 } else { 1.0 - 0.75 + 0.75 * dl / avgdl };
                let tf_part = tf / (tf + 1.2 * norm);
                score += idf * tf_part;
            }
        }
        if matched >= required {
            if ftype == "match_only_text" {
                return Ok((true, boost));
            }
            return Ok((true, boost * score.max(1e-9)));
        }
        Ok((false, 0.0))
    }

    /// `SLOP_VERIFY_INDEX`: compares index statistics with a scan.
    fn verify_match_stats(&self, field: &str, qtokens: &[String], vals: &[Value], st: &crate::search::index::MatchStats) {
        let mut cur: Vec<String> = Vec::new();
        for v in vals {
            cur.extend(self.doc_tokens(field, &value_scalar_string(v).unwrap_or_default()));
        }
        let tfs: Vec<usize> = qtokens.iter().map(|q| cur.iter().filter(|t| *t == q).count()).collect();
        // the corpus scan once per index state and query (not per document)
        let key = format!(
            "{}\u{1}{}\u{1}{}\u{1}{}\u{1}{}\u{1}{}\u{1}{}\u{1}{}",
            self.idx.uuid,
            self.idx.index_total,
            self.idx.delete_total,
            self.idx.docs.len(),
            self.idx.mappings.generation(),
            self.idx.settings.generation(),
            field,
            qtokens.join("\u{2}")
        );
        thread_local! {
            static SCANNED: std::cell::RefCell<std::collections::HashMap<String, (usize, usize, Vec<usize>)>> = std::cell::RefCell::new(std::collections::HashMap::new());
        }
        let (docs, len, dfs) = match SCANNED.with(|c| c.borrow().get(&key).cloned()) {
            Some(r) => r,
            None => {
                let r = self.scan_match_stats(field, qtokens);
                SCANNED.with(|c| {
                    let mut c = c.borrow_mut();
                    if c.len() > 64 {
                        c.clear();
                    }
                    c.insert(key, r.clone());
                });
                r
            }
        };
        if (docs, len, &dfs, cur.len(), &tfs) != (st.total_docs, st.total_len, &st.dfs, st.dl, &st.tfs) {
            eprintln!(
                "[verify-index] {} / {} match stats on {}: scan {:?} index {:?}",
                self.idx.name,
                self.id,
                field,
                (docs, len, &dfs, cur.len(), &tfs),
                (st.total_docs, st.total_len, &st.dfs, st.dl, &st.tfs)
            );
        }
    }

    fn scan_match_stats(&self, field: &str, qtokens: &[String]) -> (usize, usize, Vec<usize>) {
        let (mut docs, mut len, mut dfs) = (0usize, 0usize, vec![0usize; qtokens.len()]);
        let rfield = resolve_alias_field(self.idx, field);
        for id in &self.idx.order {
            let mut toks: Vec<String> = Vec::new();
            if let Some(raw) = self.idx.doc_values.get(id).and_then(|dv| dv.get(&rfield)) {
                for v in array_values(raw) {
                    toks.extend(self.doc_tokens(field, &value_scalar_string(&v).unwrap_or_default()));
                }
            }
            if toks.is_empty() {
                continue;
            }
            docs += 1;
            len += toks.len();
            for (qi, qt) in qtokens.iter().enumerate() {
                if toks.iter().any(|t| t == qt) {
                    dfs[qi] += 1;
                }
            }
        }
        (docs, len, dfs)
    }

    pub fn eval_match_phrase(
        &self,
        field: &str,
        raw: &Value,
        boost: f64,
        slop: f64,
    ) -> Result<(bool, f64), ApiError> {
        let pdef = mapping_field_def(self.idx, field).cloned().unwrap_or_default();
        let io = pdef.get("index_options").and_then(|v| v.as_str()).unwrap_or("");
        if io == "docs" || io == "freqs" {
            let reason = format!(
                "failed to create query: field:[{}] was indexed without position data; cannot run PhraseQuery",
                field
            );
            return Err(shard_query_error("query_shard_exception", &reason));
        }
        let (text, opts) = query_text(raw);
        let def = mapping_field_def(self.idx, field).cloned().unwrap_or_default();
        let ftype = def
            .get("type")
            .and_then(|t| t.as_str())
            .unwrap_or("")
            .to_string();
        if ftype == "boolean"
            || is_eval_numeric_type(&ftype)
            || ftype == "date"
            || ftype == "date_nanos"
            || ftype == "ip"
        {
            return self.eval_match(field, raw, boost);
        }
        if ftype == "keyword"
            || ftype == "constant_keyword"
            || ftype == "wildcard"
            || ftype == "flat_object"
        {
            if def
                .get("split_queries_on_whitespace")
                .and_then(|v| v.as_bool())
                .unwrap_or(false)
            {
                return Err(shard_query_error(
                    "query_shard_exception",
                    &format!(
                        "failed to create query: field:[{}] was indexed without position data; cannot run PhraseQuery",
                        field
                    ),
                ));
            }
            for v in self.must_values(field) {
                let s = value_scalar_string(&v).unwrap_or_default();
                if s == text {
                    return Ok((true, boost));
                }
            }
            return Ok((false, 0.0));
        }
        let qtokens = self.query_positions(field, opts, &text, true);
        if qtokens.is_empty() {
            let all = opts
                .and_then(|m| m.get("zero_terms_query"))
                .and_then(|v| v.as_str())
                .map(|v| v.eq_ignore_ascii_case("all"))
                .unwrap_or(false);
            if all {
                return Ok((true, boost));
            }
            return Ok((false, 0.0));
        }
        if let Some(r) = self.synonym_match(
            field,
            &qtokens.iter().map(|(t, _)| t.clone()).collect::<Vec<_>>(),
            true,
        ) {
            return Ok(r);
        }
        if let Some(m) = self.graph_phrase_match(field, opts, &text, slop.max(0.0) as usize) {
            return Ok(if m { (true, boost) } else { (false, 0.0) });
        }
        let gap = mapping_field_def(self.idx, field)
            .and_then(|d| d.get("position_increment_gap"))
            .and_then(|v| v.as_i64())
            .unwrap_or(100) as usize;
        let mut dtokens: Vec<(String, usize)> = Vec::new();
        let mut base = 0usize;
        for v in self.must_values(field) {
            let s = value_scalar_string(&v).unwrap_or_default();
            let part = self.doc_positions(field, &s);
            let mut max_pos = 0usize;
            for (tok, pos) in part {
                dtokens.push((tok, pos + base));
                max_pos = max_pos.max(pos + base);
            }
            base = max_pos + gap + 1;
        }
        if dtokens.is_empty() {
            return Ok((false, 0.0));
        }
        if phrase_positions_match(&qtokens, &dtokens, slop.max(0.0) as usize) {
            let norm = 1.0 + 1.0 / (1.0 + dtokens.len() as f64);
            return Ok((true, boost * norm * qtokens.len() as f64));
        }
        Ok((false, 0.0))
    }

    pub fn must_values(&self, field: &str) -> Vec<Value> {
        let (vals, _) = self.values(field);
        vals
    }

    pub fn eval_match_bool_prefix(
        &self,
        field: &str,
        raw: &Value,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let (text, opts) = query_text(raw);
        let operator = opts
            .and_then(|m| m.get("operator"))
            .and_then(|o| o.as_str())
            .unwrap_or("or")
            .to_lowercase();
        let mut fuzz = Fuzz::None;
        if let Some(spec) = opts.and_then(|m| m.get("fuzziness")) {
            match parse_fuzziness(spec) {
                Ok(f) => fuzz = f,
                Err(bad) => {
                    return Err(ApiError::new(
                        "illegal_argument_exception",
                        &format!("Invalid fuzziness value: {}", bad),
                        400,
                    ));
                }
            }
        }
        let prefix_length = opts
            .and_then(|m| m.get("prefix_length"))
            .and_then(|v| to_f64(v))
            .unwrap_or(0.0) as usize;
        let transpositions = opts
            .and_then(|m| m.get("fuzzy_transpositions"))
            .and_then(|v| v.as_bool())
            .unwrap_or(true);
        let qtokens = self.analyze_field(field, opts, &text);
        if qtokens.is_empty() {
            return Ok((false, 0.0));
        }
        let mut required = if operator == "and" { qtokens.len() } else { 1 };
        if let Some(spec) = opts.and_then(|m| m.get("minimum_should_match")) {
            match minimum_should_match_checked(spec, qtokens.len()) {
                Ok(n) => required = n,
                Err(bad) => {
                    let reason = format!("failed to create query: For input string: \"{}\"", bad);
                    let mut e = ApiError::new("search_phase_execution_exception", &reason, 400);
                    e.root_cause = Some(Box::new(ApiError::new(
                        "query_shard_exception",
                        &reason,
                        400,
                    )));
                    return Err(e);
                }
            }
        }
        let mut matched = 0usize;
        for (i, tok) in qtokens.iter().enumerate() {
            let ok = if i == qtokens.len() - 1 {
                self.eval_prefix(field, &Value::String(tok.clone()), boost)?.0
            } else {
                let edits = fuzz.edits_for(tok);
                if edits > 0 {
                    self.field_token_fuzzy(field, tok, edits, prefix_length, transpositions)
                } else {
                    self.eval_term(field, &Value::String(tok.clone()), boost)?.0
                }
            };
            if ok {
                matched += 1;
            }
        }
        if matched >= required {
            return Ok((true, boost));
        }
        Ok((false, 0.0))
    }

    fn field_token_fuzzy(
        &self,
        field: &str,
        token: &str,
        edits: usize,
        prefix_length: usize,
        transpositions: bool,
    ) -> bool {
        for v in self.must_values(field) {
            let s = value_scalar_string(&v).unwrap_or_default();
            for tok in self.doc_tokens(field, &s) {
                if tok == token || fuzzy_token_match(token, &tok, edits, prefix_length, transpositions) {
                    return true;
                }
            }
        }
        false
    }

    // -----------------------------------------------------------------------
    // bool / compound
    // -----------------------------------------------------------------------

    pub fn eval_bool(
        &self,
        raw: &Map<String, Value>,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        for k in raw.keys() {
            match k.as_str() {
                "must" | "should" | "filter" | "must_not" | "minimum_should_match" | "boost"
                | "adjust_pure_negative" | "_name" => {}
                _ => {
                    return Err(ApiError::new(
                        "x_content_parse_exception",
                        &format!(
                            "[bool] unknown field [{}] did you mean any of [must, mustNot]?",
                            k
                        ),
                        400,
                    ))
                }
            }
        }
        let mut boost = boost;
        if let Some(b) = raw.get("boost").and_then(to_f64) {
            boost *= b;
        }
        let must = as_query_list(raw.get("must"));
        let filter = as_query_list(raw.get("filter"));
        let should = as_query_list(raw.get("should"));
        let must_not = as_query_list(raw.get("must_not"));
        let mut score = 0.0;
        for list in [&must, &filter] {
            for q in list {
                let qm = match q.as_object() {
                    Some(m) => m,
                    None => return Err(ApiError::parsing("malformed bool clause")),
                };
                let (matched, sc) = self.eval(qm)?;
                if !matched {
                    return Ok((false, 0.0));
                }
                score += sc;
            }
        }
        if !filter.is_empty() {
            let mut fscore = 0.0;
            for q in &filter {
                if let Some(qm) = q.as_object() {
                    let (_, sc) = self.eval(qm)?;
                    fscore += sc;
                }
            }
            score -= fscore;
        }
        let mut should_matched = 0usize;
        for q in &should {
            let qm = match q.as_object() {
                Some(m) => m,
                None => continue,
            };
            let (matched, sc) = self.eval(qm)?;
            if matched {
                should_matched += 1;
                score += sc;
            }
        }
        let has_positives = !must.is_empty() || !filter.is_empty();
        let msm = if let Some(spec) = raw.get("minimum_should_match") {
            minimum_should_match(spec, should.len(), should_matched)
        } else if !has_positives {
            1
        } else {
            0
        };
        if !should.is_empty() && should_matched < msm {
            return Ok((false, 0.0));
        }
        let adjust = raw
            .get("adjust_pure_negative")
            .and_then(|v| v.as_bool())
            .unwrap_or(true);
        if must.is_empty() && filter.is_empty() && should.is_empty() && !must_not.is_empty() {
            if !adjust {
                return Ok((false, 0.0));
            }
        }
        for q in &must_not {
            let qm = match q.as_object() {
                Some(m) => m,
                None => continue,
            };
            let (matched, _) = self.eval(qm)?;
            if matched {
                return Ok((false, 0.0));
            }
        }
        if must.is_empty() && filter.is_empty() && should.is_empty() {
            if !must_not.is_empty() {
                return Ok((true, 0.0));
            }
            return Ok((true, boost));
        }
        Ok((true, boost * score))
    }

    pub fn eval_constant_score(
        &self,
        raw: &Map<String, Value>,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let filter = match raw.get("filter").and_then(|f| f.as_object()) {
            Some(f) => f,
            None => return Err(ApiError::parsing("[constant_score] requires a 'filter' element")),
        };
        let mut boost = boost;
        if let Some(b) = raw.get("boost").and_then(to_f64) {
            boost *= b;
        }
        let (matched, _) = self.eval(filter)?;
        if matched {
            return Ok((true, boost));
        }
        Ok((false, 0.0))
    }

    pub fn eval_dis_max(
        &self,
        raw: &Map<String, Value>,
        boost: f64,
    ) -> Result<(bool, f64), ApiError> {
        let mut boost = boost;
        if let Some(b) = raw.get("boost").and_then(to_f64) {
            boost *= b;
        }
        let tie = raw.get("tie_breaker").and_then(to_f64).unwrap_or(0.0);
        let queries = as_query_list(raw.get("queries"));
        if queries.is_empty() {
            return Err(ApiError::parsing(
                "query malformed, must start with start_object",
            ));
        }
        let mut best = 0.0;
        let mut sum = 0.0;
        let mut found = false;
        for q in &queries {
            let qm = match q.as_object() {
                Some(m) => m,
                None => continue,
            };
            let (matched, sc) = self.eval(qm)?;
            if matched {
                found = true;
                if sc > best {
                    best = sc;
                }
                sum += sc;
            }
        }
        if !found {
            return Ok((false, 0.0));
        }
        Ok((true, boost * (best + tie * (sum - best))))
    }

    // A query object holds a single clause; only the first entry is evaluated.
    #[allow(clippy::never_loop)]
    pub fn eval(&self, raw: &Map<String, Value>) -> Result<(bool, f64), ApiError> {
        if raw.is_empty() {
            return Ok((true, 1.0));
        }
        for (clause, body) in raw {
            match clause.as_str() {
                "match_all" => {
                    let mut boost = 1.0;
                    if let Some(m) = body.as_object() {
                        if let Some(b) = m.get("boost").and_then(to_f64) {
                            boost = b;
                        }
                    }
                    return Ok((true, boost));
                }
                "match_none" => return Ok((false, 0.0)),
                "term" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[term] query malformed")),
                    };
                    let (field, val) = match single_entry(bm) {
                        Some((k, v)) => (k.clone(), v.clone()),
                        None => return Err(ApiError::parsing("[term] query malformed")),
                    };
                    return self.eval_term(&field, &val, 1.0);
                }
                "terms" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[terms] query malformed")),
                    };
                    let mut field = String::new();
                    for k in bm.keys() {
                        if k != "boost" && k != "_name" {
                            field = k.clone();
                            break;
                        }
                    }
                    if field.is_empty() {
                        return Err(ApiError::parsing("[terms] query malformed"));
                    }
                    return self.eval_terms(&field, bm, 1.0);
                }
                "ids" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[ids] query malformed")),
                    };
                    return self.eval_ids(bm, 1.0);
                }
                "range" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[range] query malformed")),
                    };
                    let (field, cond_raw) = match single_entry(bm) {
                        Some((k, v)) => (k.clone(), v.clone()),
                        None => return Err(ApiError::parsing("[range] query malformed")),
                    };
                    let cond = match cond_raw.as_object() {
                        Some(c) => c.clone(),
                        None => return Err(ApiError::parsing("[range] query malformed")),
                    };
                    return self.eval_range(&field, &cond, 1.0);
                }
                "exists" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[exists] query malformed")),
                    };
                    return self.eval_exists(bm);
                }
                "prefix" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[prefix] query malformed")),
                    };
                    let (field, val) = match single_entry(bm) {
                        Some((k, v)) => (k.clone(), v.clone()),
                        None => return Err(ApiError::parsing("[prefix] query malformed")),
                    };
                    return self.eval_prefix(&field, &val, 1.0);
                }
                "wildcard" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[wildcard] query malformed")),
                    };
                    let (field, val) = match single_entry(bm) {
                        Some((k, v)) => (k.clone(), v.clone()),
                        None => return Err(ApiError::parsing("bad wildcard body")),
                    };
                    return self.eval_wildcard(&field, &val, 1.0);
                }
                "regexp" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[regexp] query malformed")),
                    };
                    let (field, val) = match single_entry(bm) {
                        Some((k, v)) => (k.clone(), v.clone()),
                        None => return Err(ApiError::parsing("[regexp] query malformed")),
                    };
                    return self.eval_regexp(&field, &val, 1.0);
                }
                "fuzzy" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[fuzzy] query malformed")),
                    };
                    let (field, val) = match single_entry(bm) {
                        Some((k, v)) => (k.clone(), v.clone()),
                        None => return Err(ApiError::parsing("[fuzzy] query malformed")),
                    };
                    return self.eval_fuzzy(&field, &val, 1.0);
                }
                "match" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[match] query malformed")),
                    };
                    if bm.len() > 1 {
                        let names: Vec<&str> = bm.keys().map(|k| k.as_str()).collect();
                        return Err(ApiError::parsing(&format!(
                            "[match] query doesn't support multiple fields, found [{}] and [{}]",
                            names[0], names[1]
                        )));
                    }
                    let (field, val) = match single_entry(bm) {
                        Some((k, v)) => (k.clone(), v.clone()),
                        None => return Err(ApiError::parsing("[match] query malformed")),
                    };
                    validate_match_query(self.idx, &field, &val)?;
                    return self.eval_match(&field, &val, 1.0);
                }
                "match_phrase" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[match_phrase] query malformed")),
                    };
                    let (field, val) = match single_entry(bm) {
                        Some((k, v)) => (k.clone(), v.clone()),
                        None => return Err(ApiError::parsing("[match_phrase] query malformed")),
                    };
                    let (_, popts) = query_text(&val);
                    let slop = popts
                        .and_then(|m| m.get("slop"))
                        .and_then(|v| to_f64(v))
                        .unwrap_or(0.0);
                    if slop < 0.0 {
                        return Err(ApiError::new(
                            "illegal_argument_exception",
                            "No negative slop allowed.",
                            400,
                        ));
                    }
                    return self.eval_match_phrase(&field, &val, 1.0, slop);
                }
                "match_phrase_prefix" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => {
                            return Err(ApiError::parsing("[match_phrase_prefix] query malformed"))
                        }
                    };
                    let (field, val) = match single_entry(bm) {
                        Some((k, v)) => (k.clone(), v.clone()),
                        None => {
                            return Err(ApiError::parsing("[match_phrase_prefix] query malformed"))
                        }
                    };
                    let (text, popts) = query_text(&val);
                    let slop = popts
                        .and_then(|m| m.get("slop"))
                        .and_then(|v| to_f64(v))
                        .unwrap_or(0.0);
                    if slop < 0.0 {
                        return Err(ApiError::new(
                            "illegal_argument_exception",
                            "No negative slop allowed.",
                            400,
                        ));
                    }
                    let max_exp = popts
                        .and_then(|m| m.get("max_expansions"))
                        .and_then(|v| v.as_i64())
                        .unwrap_or(50)
                        .max(0) as usize;
                    let qtokens = self.query_positions(&field, popts, &text, true);
                    if qtokens.is_empty() {
                        return Ok((false, 0.0));
                    }
                    let prefix = qtokens.last().map(|(t, _)| t.clone()).unwrap_or_default();
                    let resolved = resolve_alias_field(self.idx, &field);
                    let mut allowed: Vec<String> = Vec::new();
                    for dv in self.idx.doc_values.values() {
                        if let Some(vals) = dv.get(&resolved) {
                            for v in array_values(vals) {
                                let s = value_scalar_string(&v).unwrap_or_default();
                                for (tok, _) in self.doc_positions(&field, &s) {
                                    if tok.starts_with(&prefix) && !allowed.contains(&tok) {
                                        allowed.push(tok);
                                    }
                                }
                            }
                        }
                    }
                    allowed.sort();
                    allowed.truncate(max_exp);
                    let mut doc_tokens: Vec<Vec<(String, usize)>> = Vec::new();
                    for v in self.must_values(&field) {
                        let s = value_scalar_string(&v).unwrap_or_default();
                        doc_tokens.push(self.doc_positions(&field, &s));
                    }
                    for part in doc_tokens {
                        if phrase_positions_match_prefix(&qtokens, &part, slop.max(0.0) as usize, &allowed) {
                            return Ok((true, qtokens.len() as f64));
                        }
                    }
                    return Ok((false, 0.0));
                }
                "match_bool_prefix" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => {
                            return Err(ApiError::parsing("[match_bool_prefix] query malformed"))
                        }
                    };
                    let (field, val) = match single_entry(bm) {
                        Some((k, v)) => (k.clone(), v.clone()),
                        None => {
                            return Err(ApiError::parsing("[match_bool_prefix] query malformed"))
                        }
                    };
                    return self.eval_match_bool_prefix(&field, &val, 1.0);
                }
                "multi_match" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[multi_match] query malformed")),
                    };
                    return self.eval_multi_match(bm);
                }
                "bool" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[bool] query malformed")),
                    };
                    return self.eval_bool(bm, 1.0);
                }
                "constant_score" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[constant_score] query malformed")),
                    };
                    return self.eval_constant_score(bm, 1.0);
                }
                "dis_max" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[dis_max] query malformed")),
                    };
                    return self.eval_dis_max(bm, 1.0);
                }
                "boosting" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[boosting] query malformed")),
                    };
                    let positive = match bm.get("positive").and_then(|p| p.as_object()) {
                        Some(p) => p,
                        None => return Err(ApiError::parsing("[boosting] requires 'positive'")),
                    };
                    let (matched, mut sc) = self.eval(positive)?;
                    if !matched {
                        return Ok((false, 0.0));
                    }
                    if let Some(neg_raw) = bm.get("negative").and_then(|n| n.as_object()) {
                        let nf = match bm.get("negative_boost").and_then(to_f64) {
                            Some(v) if v > 0.0 => v,
                            _ => {
                                return Err(ApiError::parsing(
                                    "[boosting] query requires 'negative_boost' to be set to be a positive value",
                                ))
                            }
                        };
                        let (neg, _) = self.eval(neg_raw)?;
                        if neg {
                            sc *= nf;
                        }
                    }
                    return Ok((true, sc));
                }
                "nested" => return self.eval_nested(body),
                "has_child" => return self.eval_has_child(body),
                "has_parent" => return self.eval_has_parent(body),
                "parent_id" => return self.eval_parent_id(body),
                "geo_distance" => return self.eval_geo_distance(body),
                "geo_bounding_box" => return self.eval_geo_bounding_box(body),
                "geo_polygon" => return self.eval_geo_polygon(body),
                "geo_shape" => return self.eval_geo_shape(body),
                "script" => return crate::search::script_ctx::script_query(self, body),
                "script_score" => return crate::search::script_ctx::script_score_query(self, body),
                "function_score" => return self.eval_function_score(body),
                "query_string" => return self.eval_query_string(body, false),
                "simple_query_string" => return self.eval_simple_query_string(body),
                "combined_fields" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[combined_fields] query malformed")),
                    };
                    return self.eval_combined_fields(bm);
                }
                "more_like_this" => {
                    let bm = match body.as_object() {
                        Some(m) => m,
                        None => return Err(ApiError::parsing("[more_like_this] query malformed")),
                    };
                    return self.eval_more_like_this(bm);
                }
                "rank_feature" => return self.eval_rank_feature(body),
                "distance_feature" => return self.eval_distance_feature(body),
                "wrapper" => return self.eval_wrapper(body),
                "percolate" => return self.eval_percolate(body),
                "terms_set" => return self.eval_terms_set(body),
                "span_term" => return self.eval_span_term(body),
                "span_near" => return self.eval_span_near(body),
                "span_or" => return self.eval_span_or(body),
                "span_first" => return self.eval_span_first(body),
                "span_not" => return self.eval_span_not(body),
                "span_containing" => return self.eval_span_containing(body),
                "span_within" => return self.eval_span_within(body),
                "span_multi" => return self.eval_span_multi(body),
                "intervals" => return self.eval_intervals(body),
                "random_score" => return Ok((true, 1.0)),
                "knn" => return self.eval_knn(body),
                other => {
                    let mut e = ApiError::parsing(&format!("unknown query [{}]", other));
                    e.caused_by = Some(Box::new(ApiError::new(
                        "named_object_not_found_exception",
                        &format!("[{}] unknown query", other),
                        400,
                    )));
                    return Err(e);
                }
            }
        }
        Err(ApiError::parsing("empty query"))
    }
}

// ---------------------------------------------------------------------------
// shared helpers
// ---------------------------------------------------------------------------

pub fn single_entry(m: &Map<String, Value>) -> Option<(&String, &Value)> {
    m.iter().next()
}

pub(crate) fn validate_match_query(idx: &Index, field: &str, raw: &Value) -> Result<(), ApiError> {
    let _ = field;
    if raw.is_null() {
        return Err(ApiError::parsing("No text specified for text query"));
    }
    if let Some(m) = raw.as_object() {
        if !m.contains_key("query") {
            return Err(ApiError::parsing("No text specified for text query"));
        }
        const ALLOWED: &[&str] = &[
            "query",
            "operator",
            "analyzer",
            "boost",
            "minimum_should_match",
            "fuzziness",
            "prefix_length",
            "max_expansions",
            "fuzzy_transpositions",
            "zero_terms_query",
            "lenient",
            "cutoff_frequency",
            "auto_generate_synonyms_phrase_query",
            "fuzzy_rewrite",
            "flags",
            "_name",
        ];
        for k in m.keys() {
            if !ALLOWED.contains(&k.as_str()) {
                return Err(ApiError::parsing(&format!(
                    "[match] query does not support [{}]",
                    k
                )));
            }
        }
        if let Some(op) = m.get("operator").and_then(|o| o.as_str()) {
            let up = op.to_uppercase();
            if up != "AND" && up != "OR" {
                return Err(ApiError::new(
                    "illegal_argument_exception",
                    &format!(
                        "No enum constant org.opensearch.index.query.Operator.{}",
                        up
                    ),
                    400,
                ));
            }
        }
        if let Some(z) = m.get("zero_terms_query").and_then(|o| o.as_str()) {
            if !z.eq_ignore_ascii_case("none") && !z.eq_ignore_ascii_case("all") {
                return Err(ApiError::parsing(&format!(
                    "Unsupported zero_terms_query value [{}]",
                    z
                )));
            }
        }
        if let Some(a) = m.get("analyzer").and_then(|o| o.as_str()) {
            let known = matches!(
                a.to_lowercase().as_str(),
                "standard" | "simple" | "whitespace" | "stop" | "keyword" | "lowercase"
                    | "english" | "pattern" | "fingerprint" | "arabic" | "armenian"
                    | "basque" | "bengali" | "brazilian" | "bulgarian" | "catalan"
                    | "cjk" | "czech" | "danish" | "dutch" | "estonian" | "finnish"
                    | "french" | "galician" | "german" | "greek" | "hindi" | "hungarian"
                    | "indonesian" | "irish" | "italian" | "latvian" | "lithuanian"
                    | "norwegian" | "persian" | "portuguese" | "romanian" | "russian"
                    | "sorani" | "spanish" | "swedish" | "turkish" | "thai"
            ) || crate::analysis::analyzer_exists(&idx.settings, a);
            if !known {
                let reason = format!("[match] analyzer [{}] not found", a);
                let mut e = ApiError::new("search_phase_execution_exception", "all shards failed", 400);
                e.root_cause = Some(Box::new(ApiError::new(
                    "query_shard_exception",
                    &reason,
                    400,
                )));
                return Err(e);
            }
        }
    } else if raw.is_array() {
        return Err(ApiError::new(
            "illegal_state_exception",
            "failed to build match query",
            500,
        ));
    }
    Ok(())
}

fn parse_synonym_rules(v: &Value) -> Vec<Vec<Vec<String>>> {
    let mut out = Vec::new();
    let mut push = |line: &str| {
        let mut alts = Vec::new();
        for part in line.split(',') {
            let toks: Vec<String> = part
                .split_whitespace()
                .map(|t| t.to_lowercase())
                .collect();
            if !toks.is_empty() {
                alts.push(toks);
            }
        }
        if !alts.is_empty() {
            out.push(alts);
        }
    };
    match v {
        Value::Array(a) => {
            for e in a {
                if let Some(s) = e.as_str() {
                    push(s);
                }
            }
        }
        Value::String(s) => {
            if let Ok(parsed) = serde_json::from_str::<Value>(s) {
                if parsed.is_array() {
                    return parse_synonym_rules(&parsed);
                }
            }
            for line in s.lines() {
                if !line.trim().is_empty() && !line.trim_start().starts_with('#') {
                    push(line);
                }
            }
        }
        _ => {}
    }
    out
}

pub(crate) fn synonym_groups(idx: &Index, field: &str) -> Vec<Vec<Vec<String>>> {
    let analyzer = {
        let mut name = String::new();
        if let Some(def) = mapping_field_def(idx, field) {
            if let Some(a) = def.get("search_analyzer").and_then(|a| a.as_str()) {
                name = a.to_string();
            }
            if name.is_empty() {
                if let Some(a) = def.get("analyzer").and_then(|a| a.as_str()) {
                    name = a.to_string();
                }
            }
        }
        name
    };
    if analyzer.is_empty() {
        return Vec::new();
    }
    let mut out = Vec::new();
    let prefix = format!(".analysis.filter.");
    for (k, v) in &idx.settings {
        if k.contains(&prefix) && k.ends_with(".synonyms") {
            out.extend(parse_synonym_rules(v));
        }
    }
    out
}

pub fn query_text(raw: &Value) -> (String, Option<&Map<String, Value>>) {
    if let Some(m) = raw.as_object() {
        if let Some(q) = m.get("query") {
            return (value_to_string(q).unwrap_or_default(), Some(m));
        }
    }
    (value_to_string(raw).unwrap_or_default(), None)
}

pub fn as_query_list(v: Option<&Value>) -> Vec<Value> {
    match v {
        Some(Value::Array(a)) => a.clone(),
        Some(obj @ Value::Object(_)) => vec![obj.clone()],
        _ => Vec::new(),
    }
}

pub fn is_eval_numeric_type(t: &str) -> bool {
    matches!(
        t,
        "integer" | "long" | "short" | "byte" | "float" | "double" | "half_float"
            | "scaled_float" | "date"
    )
}

pub fn fuzziness_value(v: &Value, term: &str) -> Option<usize> {
    if let Value::String(t) = v {
        if t.starts_with("AUTO") {
            if t == "AUTO" {
                return Some(auto_fuzziness(term));
            }
            if let Some(rest) = t.strip_prefix("AUTO:") {
                let parts: Vec<&str> = rest.split(',').collect();
                let low: i64 = parts[0].trim().parse().unwrap_or(0);
                let high: i64 = if parts.len() > 1 {
                    parts[1].trim().parse().unwrap_or(0)
                } else {
                    0
                };
                let n = term.chars().count() as i64;
                if n < low {
                    return Some(0);
                }
                if n >= high {
                    return Some(2);
                }
                return Some(1);
            }
        }
    }
    to_f64(v).map(|n| n.max(0.0) as usize)
}

#[derive(Clone, Copy)]
enum Fuzz {
    None,
    Auto(usize, usize),
    Fixed(usize),
}

impl Fuzz {
    fn edits_for(self, token: &str) -> usize {
        let n = token.chars().count();
        match self {
            Fuzz::None => 0,
            Fuzz::Fixed(v) => v,
            Fuzz::Auto(low, high) => {
                if n < low {
                    0
                } else if n < high {
                    1
                } else {
                    2
                }
            }
        }
    }
}

const STOP_WORDS: &[&str] = &[
    "a", "an", "and", "are", "as", "at", "be", "but", "by", "for", "if", "in",
    "into", "is", "it", "no", "not", "of", "on", "or", "such", "that", "the",
    "their", "then", "there", "these", "they", "this", "to", "was", "will", "with",
];

pub(crate) fn analyze_positions(analyzer: &str, text: &str) -> Vec<(String, usize)> {
    if analyzer == "keyword" {
        return vec![(text.to_string(), 0)];
    }
    if analyzer == "whitespace" {
        return text
            .split_whitespace()
            .enumerate()
            .map(|(i, s)| (s.to_string(), i))
            .collect();
    }
    if analyzer == "lowercase" {
        return vec![(simple_lower(text), 0)];
    }
    let mut out = Vec::new();
    for (i, tok) in analyze(text).into_iter().enumerate() {
        if analyzer == "stop" && STOP_WORDS.contains(&tok.as_str()) {
            continue;
        }
        out.push((tok, i));
    }
    out
}

fn phrase_positions_match(q: &[(String, usize)], d: &[(String, usize)], slop: usize) -> bool {
    if q.is_empty() {
        return false;
    }
    let mut prev: Vec<(usize, usize)> = Vec::new();
    for (di, (tok, _pos)) in d.iter().enumerate() {
        if tok == &q[0].0 {
            prev.push((di, 0));
        }
    }
    if prev.is_empty() {
        return false;
    }
    for qi in 1..q.len() {
        let mut cur: Vec<(usize, usize)> = Vec::new();
        for (di, (tok, pos)) in d.iter().enumerate() {
            if tok != &q[qi].0 {
                continue;
            }
            let mut best = usize::MAX;
            for &(pdi, pcost) in &prev {
                if pdi == di {
                    continue;
                }
                let actual_gap = *pos as isize - d[pdi].1 as isize;
                let expected_gap = q[qi].1 as isize - q[qi - 1].1 as isize;
                let cost = pcost + actual_gap.abs_diff(expected_gap);
                best = best.min(cost);
            }
            if best != usize::MAX {
                cur.push((di, best));
            }
        }
        if cur.is_empty() {
            return false;
        }
        prev = cur;
    }
    prev.iter().any(|&(_, c)| c <= slop)
}

fn phrase_positions_match_prefix(
    q: &[(String, usize)],
    d: &[(String, usize)],
    slop: usize,
    allowed_last: &[String],
) -> bool {
    if q.is_empty() {
        return false;
    }
    let last = q.len() - 1;
    let tok_ok = |qi: usize, tok: &str| -> bool {
        if qi == last {
            allowed_last.iter().any(|a| a == tok)
        } else {
            tok == q[qi].0
        }
    };
    let mut prev: Vec<(usize, usize)> = Vec::new();
    for (di, (tok, _)) in d.iter().enumerate() {
        if tok_ok(0, tok) {
            prev.push((di, 0));
        }
    }
    if prev.is_empty() {
        return false;
    }
    for qi in 1..q.len() {
        let mut cur: Vec<(usize, usize)> = Vec::new();
        for (di, (tok, pos)) in d.iter().enumerate() {
            if !tok_ok(qi, tok) {
                continue;
            }
            let mut best = usize::MAX;
            for &(pdi, pcost) in &prev {
                if pdi == di {
                    continue;
                }
                let actual_gap = *pos as isize - d[pdi].1 as isize;
                let expected_gap = q[qi].1 as isize - q[qi - 1].1 as isize;
                let cost = pcost + actual_gap.abs_diff(expected_gap);
                best = best.min(cost);
            }
            if best != usize::MAX {
                cur.push((di, best));
            }
        }
        if cur.is_empty() {
            return false;
        }
        prev = cur;
    }
    prev.iter().any(|&(_, c)| c <= slop)
}

fn parse_fuzziness(spec: &Value) -> Result<Fuzz, String> {
    match spec {
        Value::Number(n) => Ok(Fuzz::Fixed(
            (n.as_i64().unwrap_or(0).max(0) as usize).min(2),
        )),
        Value::String(s) => {
            let s = s.trim();
            if let Some(rest) = s.strip_prefix("AUTO") {
                if rest.is_empty() {
                    return Ok(Fuzz::Auto(3, 6));
                }
                if let Some(args) = rest.strip_prefix(':') {
                    let mut parts = args.split(',');
                    let low = parts.next().and_then(|v| v.parse::<usize>().ok()).unwrap_or(3);
                    let high = parts.next().and_then(|v| v.parse::<usize>().ok()).unwrap_or(6);
                    return Ok(Fuzz::Auto(low, high));
                }
                return Err(s.to_string());
            }
            s.parse::<usize>()
                .map(|n| Fuzz::Fixed(n.min(2)))
                .map_err(|_| s.to_string())
        }
        _ => Ok(Fuzz::None),
    }
}

fn fuzzy_token_match(q: &str, cand: &str, max_edits: usize, prefix_length: usize, transpositions: bool) -> bool {
    let qc: Vec<char> = q.chars().collect();
    let cc: Vec<char> = cand.chars().collect();
    let prefix = prefix_length.min(qc.len()).min(cc.len());
    if qc[..prefix] != cc[..prefix] {
        return false;
    }
    let limit = max_edits;
    if limit == 0 {
        return false;
    }
    if qc[prefix..] == cc[prefix..] {
        return true;
    }
    damerau_within(&qc[prefix..], &cc[prefix..], limit, transpositions)
}

fn damerau_within(a: &[char], b: &[char], limit: usize, transpositions: bool) -> bool {
    let n = a.len();
    let m = b.len();
    if n.abs_diff(m) > limit {
        return false;
    }
    let mut prev2: Vec<usize> = vec![0; m + 1];
    let mut prev: Vec<usize> = (0..=m).collect();
    let mut cur = vec![0usize; m + 1];
    for i in 1..=n {
        cur[0] = i;
        let mut row_min = cur[0];
        for j in 1..=m {
            let cost = if a[i - 1] == b[j - 1] { 0 } else { 1 };
            let mut v = (prev[j] + 1).min(cur[j - 1] + 1).min(prev[j - 1] + cost);
            if transpositions && i > 1 && j > 1 && a[i - 1] == b[j - 2] && a[i - 2] == b[j - 1] {
                v = v.min(prev2[j - 2] + 1);
            }
            cur[j] = v;
            row_min = row_min.min(v);
        }
        if row_min > limit {
            return false;
        }
        std::mem::swap(&mut prev2, &mut prev);
        std::mem::swap(&mut prev, &mut cur);
    }
    prev[m] <= limit
}

pub fn minimum_should_match(spec: &Value, clause_count: usize, _matched: usize) -> usize {
    minimum_should_match_checked(spec, clause_count).unwrap_or(1)
}

fn msm_one(rule: &str, clause_count: usize) -> Result<i64, String> {
    let rule = rule.trim();
    if rule.is_empty() {
        return Ok(1);
    }
    if let Some(pct) = rule.strip_suffix('%') {
        let neg = pct.starts_with('-');
        let pct = pct.trim_start_matches('-');
        let p: f64 = pct.parse().map_err(|_| pct.to_string())?;
        let v = (p / 100.0 * clause_count as f64) as i64;
        if neg {
            let req = clause_count as i64 - v;
            return Ok(if req <= 0 { 1 } else { req });
        }
        return Ok(v);
    }
    if let Ok(n) = rule.parse::<i64>() {
        if n < 0 {
            let req = clause_count as i64 + n;
            return Ok(if req <= 0 { 1 } else { req });
        }
        return Ok(n);
    }
    Err(rule.to_string())
}

pub fn minimum_should_match_checked(spec: &Value, clause_count: usize) -> Result<usize, String> {
    let text = match spec {
        Value::Number(n) => n.to_string(),
        Value::String(s) => s.clone(),
        _ => return Ok(1),
    };
    let mut conditional: Option<&str> = None;
    for part in text.split_whitespace() {
        if let Some(lt) = part.find('<') {
            let (cond, rest) = part.split_at(lt);
            let rest = &rest[1..];
            let cond: i64 = cond.parse().map_err(|_| cond.to_string())?;
            if clause_count as i64 > cond {
                conditional = Some(rest);
            }
        } else {
            conditional = Some(part);
            break;
        }
    }
    let rule = match conditional {
        Some(r) => r,
        None => return Ok(clause_count),
    };
    let required = msm_one(rule, clause_count)?;
    Ok(required.max(1) as usize)
}

fn replace_unescaped_at(pattern: &str) -> String {
    let mut out = String::new();
    let mut esc = false;
    for c in pattern.chars() {
        if esc {
            out.push(c);
            esc = false;
            continue;
        }
        match c {
            '\\' => {
                out.push(c);
                esc = true;
            }
            '@' => out.push_str(".*"),
            other => out.push(other),
        }
    }
    out
}

fn expand_intervals(pattern: &str) -> String {
    let mut out = String::new();
    let chars: Vec<char> = pattern.chars().collect();
    let mut i = 0usize;
    while i < chars.len() {
        if chars[i] == '<' {
            if let Some(end) = pattern[i + 1..].find('>') {
                let inner = &pattern[i + 1..i + 1 + end];
                if let Some((a, b)) = inner.split_once('-') {
                    if let (Ok(a), Ok(b)) = (a.parse::<i64>(), b.parse::<i64>()) {
                        if a <= b && b - a <= 1000 {
                            out.push('(');
                            for n in a..=b {
                                if n > a {
                                    out.push('|');
                                }
                                out.push_str(&n.to_string());
                            }
                            out.push(')');
                            i += end + 2;
                            continue;
                        }
                    }
                }
            }
        }
        out.push(chars[i]);
        i += 1;
    }
    out
}

type RegexCache = RefCell<HashMap<String, Arc<Regex>>>;

thread_local! {
    static WILDCARD_REGEXES: RegexCache = RefCell::new(HashMap::new());
    static SEARCH_REGEXES: RegexCache = RefCell::new(HashMap::new());
}

pub fn wildcard_regex(pattern: &str) -> Arc<Regex> {
    regex_from_cache(&WILDCARD_REGEXES, pattern, compile_wildcard_regex)
        .unwrap_or_else(|_| Arc::new(Regex::new("^$").unwrap()))
}

pub(super) fn search_regex(pattern: &str) -> Result<Arc<Regex>, regex::Error> {
    regex_from_cache(&SEARCH_REGEXES, pattern, Regex::new)
}

fn regex_from_cache(
    cache: &'static LocalKey<RegexCache>,
    pattern: &str,
    compile: impl FnOnce(&str) -> Result<Regex, regex::Error>,
) -> Result<Arc<Regex>, regex::Error> {
    // The evaluator can visit the same wildcard for every candidate.
    // Reuse its compiled program and scratch space on the same worker.
    if pattern.len() > 256 {
        return compile(pattern).map(Arc::new);
    }
    cache.with(|cache| {
        if let Some(regex) = cache.borrow().get(pattern) {
            return Ok(Arc::clone(regex));
        }
        let regex = Arc::new(compile(pattern)?);
        let mut cache = cache.borrow_mut();
        if cache.len() >= 32 {
            cache.clear();
        }
        cache.insert(pattern.to_owned(), Arc::clone(&regex));
        Ok(regex)
    })
}

fn compile_wildcard_regex(pattern: &str) -> Result<Regex, regex::Error> {
    let mut b = String::from("^");
    let mut chars = pattern.chars().peekable();
    while let Some(ch) = chars.next() {
        match ch {
            '\\' => {
                if let Some(next) = chars.next() {
                    b.push_str(&regex::escape(&next.to_string()));
                } else {
                    b.push_str(&regex::escape("\\"));
                }
            }
            '*' => b.push_str(".*"),
            '?' => b.push('.'),
            other => b.push_str(&regex::escape(&other.to_string())),
        }
    }
    b.push('$');
    Regex::new(&b)
}

pub fn is_integer_kind(t: &str) -> bool {
    matches!(
        t,
        "byte" | "short" | "integer" | "long" | "unsigned_long" | "integer_range" | "long_range"
    )
}

pub fn btree_to_map(values: BTreeMap<String, Vec<Value>>) -> Map<String, Value> {
    let mut out = Map::new();
    for (k, v) in values {
        out.insert(k, Value::Array(v));
    }
    out
}

/// The BM25 score of `match` from index statistics: the same formula as
/// the scanning path of [`QueryCtx::eval_match`].
pub(crate) fn score_match(
    def: &Map<String, Value>,
    ftype: &str,
    qtokens: &[String],
    required: usize,
    boost: f64,
    st: &crate::search::index::MatchStats,
) -> (bool, f64) {
    MatchScorer::new(def, ftype, required, boost, st.total_docs, st.total_len)
        .score(st.dl, st.tfs[..qtokens.len()].iter().copied(), |i| match_idf(st.total_docs, st.dfs[i]))
}

pub(crate) fn match_idf(total_docs: usize, doc_freq: usize) -> f64 {
    let n = total_docs as f64;
    let df = doc_freq as f64;
    (1.0 + (n - df + 0.5) / (df + 0.5)).ln()
}

pub(crate) struct MatchScorer {
    avgdl: f64,
    docs_only: bool,
    norms_off: bool,
    constant_score: bool,
    required: usize,
    boost: f64,
}

impl MatchScorer {
    pub(crate) fn new(def: &Map<String, Value>, ftype: &str, required: usize, boost: f64,
        total_docs: usize, total_len: usize) -> Self {
        Self {
            avgdl: if total_docs > 0 { total_len as f64 / total_docs as f64 } else { 1.0 },
            docs_only: def.get("index_options").and_then(Value::as_str) == Some("docs"),
            norms_off: def.get("norms").and_then(Value::as_bool) == Some(false),
            constant_score: ftype == "match_only_text",
            required,
            boost,
        }
    }

    #[inline(always)]
    pub(crate) fn score(&self, dl: usize, frequencies: impl Iterator<Item = usize>,
        idf: impl Fn(usize) -> f64) -> (bool, f64) {
        let norm = if self.norms_off { 1.0 } else { 1.0 - 0.75 + 0.75 * dl as f64 / self.avgdl };
        let mut matched = 0usize;
        let mut score = 0.0;
        for (i, freq) in frequencies.enumerate() {
            if freq > 0 {
                matched += 1;
                let tf = if self.docs_only { 1.0 } else { freq as f64 };
                let tf_part = tf / (tf + 1.2 * norm);
                score += idf(i) * tf_part;
            }
        }
        if matched >= self.required {
            if self.constant_score {
                return (true, self.boost);
            }
            return (true, self.boost * score.max(1e-9));
        }
        (false, 0.0)
    }
}

/// See [`QueryCtx::range_prep`].
pub(crate) struct RangePrep {
    def: Map<String, Value>,
    pub(crate) ftype: String,
    relation: String,
    boost: Option<f64>,
    lower: Option<(Value, bool)>,
    upper: Option<(Value, bool)>,
    pub(crate) bounds: Result<(Option<Value>, Option<Value>), ApiError>,
    /// The parsed bounds when both are numbers or absent (and the field type
    /// compares numbers with [`numeric_less`]).
    lower_parts: Option<Option<NumParts>>,
    upper_parts: Option<Option<NumParts>>,
}

impl RangePrep {
    /// Closed bounds that select exactly the same values in the f64 index.
    pub(crate) fn exact_numeric_bounds(&self) -> Option<(f64, f64)> {
        let integer = match self.ftype.as_str() {
            "byte" | "short" | "integer" | "long" | "date" => true,
            "float" | "double" | "half_float" => false,
            _ => return None,
        };
        let close_bound = |value: &Value, inclusive: bool, lower: bool| {
            if integer {
                let step = if inclusive { 0 } else if lower { 1 } else { -1 };
                let value = value.as_i64()?.checked_add(step)?;
                // At ±2^53, rounding a larger integer could move it onto the
                // boundary. Small integer fields cannot store such neighbors.
                if matches!(self.ftype.as_str(), "long" | "date") && value.unsigned_abs() >= 1 << 53 {
                    return None;
                }
                Some(value as f64)
            } else {
                let value = value.as_f64()?;
                Some(if inclusive { value } else if lower { value.next_up() } else { value.next_down() })
            }
        };
        let (lo, hi) = self.bounds.as_ref().ok()?;
        let lower = match lo {
            Some(value) => close_bound(value, self.lower.as_ref()?.1, true)?,
            None => f64::NEG_INFINITY,
        };
        let upper = match hi {
            Some(value) => close_bound(value, self.upper.as_ref()?.1, false)?,
            None => f64::INFINITY,
        };
        Some((lower, upper))
    }
}

/// A JSON number as [`cmp_ord`] reads it (each form parsed once).
#[derive(Clone, Copy)]
pub(crate) struct NumParts {
    i: Option<i64>,
    u: Option<u64>,
    f: Option<f64>,
}

impl NumParts {
    pub(crate) fn of(n: &Number) -> NumParts {
        NumParts { i: n.as_i64(), u: n.as_u64(), f: n.as_f64() }
    }

    /// [`cmp_ord`] of two numbers.
    pub(crate) fn cmp(&self, b: &NumParts) -> i32 {
        let ord = |c: std::cmp::Ordering| match c {
            std::cmp::Ordering::Less => -1,
            std::cmp::Ordering::Greater => 1,
            std::cmp::Ordering::Equal => 0,
        };
        if let (Some(x), Some(y)) = (self.i, b.i) {
            return ord(x.cmp(&y));
        }
        if let (Some(x), Some(y)) = (self.u, b.u) {
            return ord(x.cmp(&y));
        }
        if let (Some(x), Some(y)) = (self.i, b.u) {
            if x < 0 {
                return -1;
            }
            return ord((x as u64).cmp(&y));
        }
        if let (Some(x), Some(y)) = (self.u, b.i) {
            if y < 0 {
                return 1;
            }
            return ord(x.cmp(&(y as u64)));
        }
        let af = self.f.unwrap_or(0.0);
        let bf = b.f.unwrap_or(0.0);
        if af < bf {
            -1
        } else if af > bf {
            1
        } else {
            0
        }
    }
}

type RangePrepEntry = ((u64, u64, u64), String, Map<String, Value>, std::rc::Rc<RangePrep>);

thread_local! {
    /// Prepared `range` queries of the current request (by field and condition).
    static RANGE_PREPS: std::cell::RefCell<Vec<RangePrepEntry>> = const { std::cell::RefCell::new(Vec::new()) };
    static REQUEST_EPOCH: std::cell::Cell<u64> = const { std::cell::Cell::new(0) };
}

static EPOCHS: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(1);

/// Starts a new request on this thread: per-request memos (such as parsed
/// `now` date bounds) are not reused by later requests.
pub fn new_request_epoch() {
    REQUEST_EPOCH.with(|e| e.set(EPOCHS.fetch_add(1, std::sync::atomic::Ordering::Relaxed)));
}

fn request_epoch() -> u64 {
    REQUEST_EPOCH.with(|e| e.get())
}
