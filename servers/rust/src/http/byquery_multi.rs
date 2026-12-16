//! `_delete_by_query` / `_update_by_query` over an index expression (`_all`,
//! wildcards, lists): the request runs on every open index it resolves to and
//! the reports add up.

use serde_json::{json, Map, Value};

use axum::response::Response;

use crate::errors::{err_response, json_response, ApiError};
use crate::http::docs::{delete_by_query_one, update_by_query_one};
use crate::http::shared::{parse_expand_wildcards, parse_resolve_params, resolve_spec2, ResolveOpts2};
use crate::http::Req;
use crate::model::Store;

pub fn handle_delete_by_query(store: &mut Store, req: &Req, name: &str) -> Response {
    run(store, req, name, true)
}

pub fn handle_update_by_query(store: &mut Store, req: &Req, name: &str) -> Response {
    run(store, req, name, false)
}

pub(super) fn resolve_targets(store: &Store, req: &Req, name: &str) -> Result<Vec<String>, ApiError> {
    let opts = target_options(req)?;
    resolve_spec2(store, name, &opts)
}

fn target_options(req: &Req) -> Result<ResolveOpts2, ApiError> {
    let mut opts = parse_resolve_params(req, ResolveOpts2::default());
    if let Some(expand) = req.param("expand_wildcards") {
        opts.expand = Some(parse_expand_wildcards(expand, None)?);
    }
    Ok(opts)
}

fn run(store: &mut Store, req: &Req, name: &str, delete: bool) -> Response {
    let one = |store: &mut Store, name: &str| {
        if delete {
            delete_by_query_one(store, req, name)
        } else {
            update_by_query_one(store, req, name)
        }
    };
    let finish = |r: Result<(u16, Value), Response>| match r {
        Ok((status, v)) => json_response(status, ordered(v)),
        Err(resp) => resp,
    };
    if name != "_all" && !name.contains([',', '*', '?']) {
        if let Err(e) = target_options(req) {
            return err_response(e);
        }
        return finish(one(store, name));
    }
    let mut names = match resolve_targets(store, req, name) {
        Ok(v) => v,
        Err(e) => {
            if let Some(access) = &req.index_access {
                let write_action = if delete {
                    crate::http::security::DELETE
                } else {
                    crate::http::security::UPDATE
                };
                if !name.is_empty() {
                    if !access.allowed(crate::http::security::SEARCH, name) {
                        return err_response(access.denied(crate::http::security::SEARCH));
                    }
                    if !access.allowed(write_action, name) {
                        return err_response(access.denied(write_action));
                    }
                }
            }
            return err_response(e);
        }
    };
    names.retain(|name| !store.indices[name].closed);
    if let Some(access) = &req.index_access {
        let write_action = if delete {
            crate::http::security::DELETE
        } else {
            crate::http::security::UPDATE
        };
        if let Err(e) = access.check_indices(&names) {
            return err_response(e);
        }
        if let Err(e) = access.check_index_names(&names, write_action) {
            return err_response(e);
        }
    }
    if names.len() == 1 {
        return finish(one(store, &names[0]));
    }
    let mut status = 200u16;
    let mut merged: Option<Map<String, Value>> = None;
    for n in &names {
        let (st, v) = match one(store, n) {
            Ok(r) => r,
            Err(resp) => return resp,
        };
        status = status.max(st);
        let Value::Object(o) = v else { continue };
        match &mut merged {
            None => merged = Some(o),
            Some(m) => add_report(m, &o),
        }
    }
    let out = match merged {
        Some(m) => Value::Object(m),
        None => empty_report(delete),
    };
    json_response(status, ordered(out))
}

/// The report with "updated" (update by query) right after "total", where
/// OpenSearch writes it.
fn ordered(v: Value) -> Value {
    let Value::Object(m) = v else { return v };
    if !m.contains_key("updated") {
        return Value::Object(m);
    }
    let updated = m.get("updated").cloned().unwrap_or(json!(0));
    let mut out = Map::new();
    for (k, val) in m {
        if k == "updated" {
            continue;
        }
        let total = k == "total";
        out.insert(k, val);
        if total {
            out.insert("updated".to_string(), updated.clone());
        }
    }
    Value::Object(out)
}

/// Adds the counters of report `b` to `a`.
fn add_report(a: &mut Map<String, Value>, b: &Map<String, Value>) {
    for (k, v) in b {
        match (k.as_str(), a.get_mut(k)) {
            ("took", Some(x)) => *x = json!(x.as_i64().unwrap_or(0).max(v.as_i64().unwrap_or(0))),
            ("timed_out" | "requests_per_second" | "throttled_until_millis", _) => {}
            ("failures", Some(Value::Array(x))) => x.extend(v.as_array().cloned().unwrap_or_default()),
            ("retries", Some(Value::Object(x))) => {
                if let Value::Object(y) = v {
                    for (rk, rv) in y {
                        let sum = x.get(rk).and_then(|n| n.as_i64()).unwrap_or(0) + rv.as_i64().unwrap_or(0);
                        x.insert(rk.clone(), json!(sum));
                    }
                }
            }
            (_, Some(x)) if x.is_i64() && v.is_i64() => *x = json!(x.as_i64().unwrap() + v.as_i64().unwrap()),
            (_, None) => {
                a.insert(k.clone(), v.clone());
            }
            _ => {}
        }
    }
}

fn empty_report(delete: bool) -> Value {
    let mut m = Map::new();
    m.insert("took".into(), json!(0));
    m.insert("timed_out".into(), json!(false));
    m.insert("total".into(), json!(0));
    if !delete {
        m.insert("updated".into(), json!(0));
    }
    m.insert("deleted".into(), json!(0));
    m.insert("batches".into(), json!(0));
    m.insert("version_conflicts".into(), json!(0));
    m.insert("noops".into(), json!(0));
    m.insert("retries".into(), json!({"bulk": 0, "search": 0}));
    m.insert("throttled_millis".into(), json!(0));
    m.insert("requests_per_second".into(), json!(-1.0));
    m.insert("throttled_until_millis".into(), json!(0));
    m.insert("failures".into(), json!([]));
    Value::Object(m)
}
