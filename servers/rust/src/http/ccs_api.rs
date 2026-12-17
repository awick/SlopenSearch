//! Cross-Cluster Search (CCS) and remote cluster management (`/_remote/info`,
//! `cluster.remote.<alias>.*` validation, and `alias:index` fan-out for
//! `_search`, `_msearch`, `_count`, `_field_caps`, and `_resolve/index`).

use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::atomic::AtomicBool;
use std::sync::Arc;

use axum::http::HeaderMap;
use axum::response::Response;
use serde_json::{json, Map, Value};

use crate::errors::{err_response, json_response, ApiError};
use crate::http::{method_not_allowed, shared, Req};
use crate::model::Store;
use crate::resp::glob_match;

#[derive(Clone, Debug)]
pub struct RemoteClusterConfig {
    pub alias: String,
    pub mode: String, // "sniff" or "proxy"
    pub seeds: Vec<String>,
    pub proxy_address: String,
    pub skip_unavailable: bool,
}

pub fn parse_string_slice_setting(v: &Value) -> Vec<String> {
    match v {
        Value::Array(arr) => arr
            .iter()
            .map(setting_to_string)
            .map(|s| s.trim().to_string())
            .filter(|s| !s.is_empty())
            .collect(),
        Value::String(s) => s
            .split(',')
            .map(|p| p.trim().to_string())
            .filter(|p| !p.is_empty())
            .collect(),
        _ => vec![],
    }
}

fn setting_to_string(v: &Value) -> String {
    match v {
        Value::String(s) => s.clone(),
        Value::Bool(b) => b.to_string(),
        Value::Number(n) => n.to_string(),
        Value::Null => String::new(),
        other => other.to_string(),
    }
}

pub fn remote_clusters(store: &Store) -> BTreeMap<String, RemoteClusterConfig> {
    let mut merged: Map<String, Value> = Map::new();
    for (k, v) in &store.cluster_persistent {
        if k.starts_with("cluster.remote.") {
            merged.insert(k.clone(), v.clone());
        }
    }
    for (k, v) in &store.cluster_transient {
        if k.starts_with("cluster.remote.") {
            merged.insert(k.clone(), v.clone());
        }
    }
    let mut by_alias: BTreeMap<String, RemoteClusterConfig> = BTreeMap::new();
    for (k, v) in &merged {
        let rest = match k.strip_prefix("cluster.remote.") {
            Some(r) => r,
            None => continue,
        };
        let Some((alias, field)) = rest.split_once('.') else {
            continue;
        };
        if alias.is_empty() || field.is_empty() {
            continue;
        }
        let cfg = by_alias
            .entry(alias.to_string())
            .or_insert_with(|| RemoteClusterConfig {
                alias: alias.to_string(),
                mode: "sniff".to_string(),
                seeds: vec![],
                proxy_address: String::new(),
                skip_unavailable: false,
            });
        match field {
            "mode" => cfg.mode = setting_to_string(v).trim().to_ascii_lowercase(),
            "proxy_address" => cfg.proxy_address = setting_to_string(v).trim().to_string(),
            "skip_unavailable" => {
                cfg.skip_unavailable = setting_to_string(v).trim().eq_ignore_ascii_case("true")
            }
            "seeds" => cfg.seeds = parse_string_slice_setting(v),
            _ => {}
        }
    }
    let mut out = BTreeMap::new();
    for (alias, mut cfg) in by_alias {
        if cfg.mode == "proxy" && !cfg.proxy_address.is_empty() {
            out.insert(alias, cfg);
        } else if cfg.mode != "proxy" && !cfg.seeds.is_empty() {
            cfg.mode = "sniff".to_string();
            out.insert(alias, cfg);
        }
    }
    out
}

fn validate_host_port(seed: &str) -> bool {
    let Some((host, port_str)) = seed.rsplit_once(':') else {
        return false;
    };
    if host.is_empty() || port_str.is_empty() {
        return false;
    }
    // Reject bare IPv6 without brackets if multiple colons without leading '['.
    if host.contains(':') && !(host.starts_with('[') && host.ends_with(']')) {
        return false;
    }
    matches!(port_str.parse::<u16>(), Ok(p) if p >= 1)
}

pub fn validate_remote_cluster_settings(
    store: &Store,
    candidates: &Map<String, Value>,
) -> Result<(), ApiError> {
    let mut effective: Map<String, Value> = Map::new();
    for (k, v) in &store.cluster_persistent {
        if k.starts_with("cluster.remote.") {
            effective.insert(k.clone(), v.clone());
        }
    }
    for (k, v) in &store.cluster_transient {
        if k.starts_with("cluster.remote.") {
            effective.insert(k.clone(), v.clone());
        }
    }
    let mut touched_aliases: HashSet<String> = HashSet::new();
    for (k, v) in candidates {
        if !k.starts_with("cluster.remote.") {
            continue;
        }
        if v.is_null() {
            if k.contains('*') || k.contains('?') {
                let matching: Vec<String> = effective
                    .keys()
                    .filter(|ek| glob_match(k, ek))
                    .cloned()
                    .collect();
                for mk in matching {
                    effective.remove(&mk);
                }
            } else {
                effective.remove(k);
            }
            continue;
        }
        let rest = &k["cluster.remote.".len()..];
        let Some((alias, field)) = rest.split_once('.') else {
            continue;
        };
        if alias.is_empty() || field.is_empty() {
            continue;
        }
        touched_aliases.insert(alias.to_string());
        effective.insert(k.clone(), v.clone());
        match field {
            "mode" => {
                let mode = setting_to_string(v).trim().to_ascii_lowercase();
                if mode != "sniff" && mode != "proxy" {
                    return Err(ApiError::new(
                        "illegal_argument_exception",
                        &format!(
                            "No enum constant org.opensearch.transport.RemoteConnectionStrategy.ConnectionStrategy.{}",
                            mode.to_ascii_uppercase()
                        ),
                        400,
                    ));
                }
            }
            "seeds" => {
                let seeds = parse_string_slice_setting(v);
                for seed in seeds {
                    if !validate_host_port(&seed) {
                        return Err(ApiError::new(
                            "illegal_argument_exception",
                            &format!(
                                "remote hosts need to be configured as [host:port], found [{}] instead",
                                seed
                            ),
                            400,
                        ));
                    }
                }
            }
            _ => {}
        }
    }

    for alias in touched_aliases {
        let mode = effective
            .get(&format!("cluster.remote.{alias}.mode"))
            .filter(|v| !v.is_null())
            .map(|v| setting_to_string(v).trim().to_ascii_lowercase())
            .unwrap_or_else(|| "sniff".to_string());
        let seeds = effective
            .get(&format!("cluster.remote.{alias}.seeds"))
            .map(parse_string_slice_setting)
            .unwrap_or_default();
        let proxy_addr = effective
            .get(&format!("cluster.remote.{alias}.proxy_address"))
            .filter(|v| !v.is_null())
            .map(|v| setting_to_string(v).trim().to_string())
            .unwrap_or_default();
        if mode == "proxy" && !seeds.is_empty() {
            return Err(ApiError::new(
                "illegal_argument_exception",
                &format!(
                    "Setting \"cluster.remote.{alias}.seeds\" cannot be used with the configured \"cluster.remote.{alias}.mode\" [required=SNIFF, configured=PROXY]"
                ),
                400,
            ));
        }
        let skip_key = format!("cluster.remote.{alias}.skip_unavailable");
        if let Some(sv) = candidates.get(&skip_key) {
            if !sv.is_null() {
                let enabled =
                    (mode == "proxy" && !proxy_addr.is_empty()) || (mode != "proxy" && !seeds.is_empty());
                if !enabled {
                    return Err(ApiError::new(
                        "illegal_argument_exception",
                        &format!(
                            "Cannot configure setting [cluster.remote.{alias}.skip_unavailable] if remote cluster is not enabled."
                        ),
                        400,
                    ));
                }
            }
        }
    }
    Ok(())
}

pub fn handle_remote_info_ccs(store: &Store, req: &Req) -> Response {
    if req.method != "GET" && req.method != "HEAD" {
        return method_not_allowed(req, &["GET"]);
    }
    let remotes = remote_clusters(store);
    let mut out = Map::new();
    for (alias, cfg) in &remotes {
        if cfg.mode == "proxy" {
            let ok = crate::cluster::probe_remote(&cfg.proxy_address).is_some();
            let sockets = if ok { 18 } else { 0 };
            out.insert(
                alias.clone(),
                json!({
                    "connected": ok,
                    "mode": "proxy",
                    "proxy_address": cfg.proxy_address,
                    "server_name": "",
                    "num_proxy_sockets_connected": sockets,
                    "max_proxy_socket_connections": 18,
                    "initial_connect_timeout": "30s",
                    "skip_unavailable": cfg.skip_unavailable,
                }),
            );
        } else {
            let mut connected = false;
            let mut num_nodes = 0usize;
            for seed in &cfg.seeds {
                if let Some((_, nc)) = crate::cluster::probe_remote(seed) {
                    connected = true;
                    num_nodes = nc.min(3);
                    break;
                }
            }
            out.insert(
                alias.clone(),
                json!({
                    "connected": connected,
                    "mode": "sniff",
                    "seeds": cfg.seeds,
                    "num_nodes_connected": num_nodes,
                    "max_connections_per_cluster": 3,
                    "initial_connect_timeout": "30s",
                    "skip_unavailable": cfg.skip_unavailable,
                }),
            );
        }
    }
    json_response(200, Value::Object(out))
}

pub fn split_ccs_targets(
    spec: &str,
    remotes: &BTreeMap<String, RemoteClusterConfig>,
) -> (Vec<String>, BTreeMap<String, Vec<String>>) {
    let mut local_targets = Vec::new();
    let mut remote_targets: BTreeMap<String, Vec<String>> = BTreeMap::new();
    if spec.is_empty() || remotes.is_empty() {
        return (local_targets, remote_targets);
    }
    for tok in spec.split(',') {
        let tok = tok.trim();
        if tok.is_empty() {
            continue;
        }
        let Some((alias_pat, idx_part)) = tok.split_once(':') else {
            local_targets.push(tok.to_string());
            continue;
        };
        if alias_pat.is_empty() || idx_part.is_empty() {
            local_targets.push(tok.to_string());
            continue;
        }
        let mut matched: Vec<String> = Vec::new();
        if alias_pat.contains('*') || alias_pat.contains('?') {
            for alias in remotes.keys() {
                if glob_match(alias_pat, alias) {
                    matched.push(alias.clone());
                }
            }
        } else if remotes.contains_key(alias_pat) {
            matched.push(alias_pat.to_string());
        }
        if matched.is_empty() {
            // Unknown alias is treated as a local index name.
            local_targets.push(tok.to_string());
            continue;
        }
        for alias in matched {
            remote_targets
                .entry(alias)
                .or_default()
                .push(idx_part.to_string());
        }
    }
    (local_targets, remote_targets)
}

pub fn has_ccs_target(store: &Store, spec: &str) -> bool {
    if !spec.contains(':') {
        return false;
    }
    let remotes = remote_clusters(store);
    if remotes.is_empty() {
        return false;
    }
    let (_, remote_targets) = split_ccs_targets(spec, &remotes);
    !remote_targets.is_empty()
}

fn resolve_remote_http_addr(cfg: &RemoteClusterConfig) -> Option<String> {
    if cfg.mode == "proxy" {
        return crate::cluster::probe_remote(&cfg.proxy_address).map(|(addr, _)| addr);
    }
    for seed in &cfg.seeds {
        if let Some((addr, _)) = crate::cluster::probe_remote(seed) {
            return Some(addr);
        }
    }
    None
}

fn url_encode_query_val(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for b in s.bytes() {
        if b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.' | b'~' | b',' | b'*' | b':') {
            out.push(b as char);
        } else {
            out.push_str(&format!("%{:02X}", b));
        }
    }
    out
}

fn build_query_string(params: &[(String, String)], exclude: &[&str]) -> String {
    let mut parts = Vec::new();
    for (k, v) in params {
        if exclude.contains(&k.as_str()) {
            continue;
        }
        if v.is_empty() {
            parts.push(url_encode_query_val(k));
        } else {
            parts.push(format!(
                "{}={}",
                url_encode_query_val(k),
                url_encode_query_val(v)
            ));
        }
    }
    if parts.is_empty() {
        String::new()
    } else {
        format!("?{}", parts.join("&"))
    }
}

fn connect_transport_err(cfg: &RemoteClusterConfig) -> Value {
    let addr = if cfg.mode == "proxy" && !cfg.proxy_address.is_empty() {
        cfg.proxy_address.as_str()
    } else if let Some(s) = cfg.seeds.first() {
        s.as_str()
    } else {
        cfg.alias.as_str()
    };
    let reason = format!("[][{addr}] connect_exception");
    let caused_by = json!({
        "type": "connect_exception",
        "reason": format!("Connection refused (connect failed): /{addr}"),
    });
    json!({
        "error": {
            "root_cause": [{"type": "connect_transport_exception", "reason": reason}],
            "type": "connect_transport_exception",
            "reason": reason,
            "caused_by": caused_by,
        },
        "status": 500,
    })
}

fn ccs_minimize_roundtrips(req: &Req) -> bool {
    match req.param("ccs_minimize_roundtrips") {
        Some(v) => !v.eq_ignore_ascii_case("false"),
        None => true,
    }
}

fn validate_ccs_params(req: &Req) -> Option<ApiError> {
    if let Some(mr) = req.param("ccs_minimize_roundtrips") {
        if mr.eq_ignore_ascii_case("false") && req.param("max_concurrent_shard_requests").is_some() {
            // allowed
        }
        if mr.eq_ignore_ascii_case("false") && req.param("num_reduce_phases").is_some() {
            return Some(ApiError::new(
                "illegal_argument_exception",
                "num_reduce_phases can only be set when ccs_minimize_roundtrips is true",
                400,
            ));
        }
    }
    None
}

fn json_int(v: Option<&Value>) -> i64 {
    match v {
        Some(Value::Number(n)) => n.as_i64().or_else(|| n.as_f64().map(|f| f as i64)).unwrap_or(0),
        _ => 0,
    }
}

fn json_f64(v: Option<&Value>) -> Option<f64> {
    match v {
        Some(Value::Number(n)) => n.as_f64(),
        _ => None,
    }
}

fn prefix_hit_indices(hits: &mut [Value], alias: &str) {
    if alias.is_empty() {
        return;
    }
    for h in hits.iter_mut() {
        if let Some(obj) = h.as_object_mut() {
            if let Some(idx) = obj.get("_index").and_then(|v| v.as_str()) {
                let prefixed = format!("{alias}:{idx}");
                obj.insert("_index".to_string(), Value::String(prefixed));
            }
        }
    }
}

fn parse_sort_dirs(body: &Value) -> Vec<bool> {
    let mut dirs = Vec::new();
    let Some(sort_val) = body.get("sort") else {
        return dirs;
    };
    let items: Vec<&Value> = match sort_val {
        Value::Array(a) => a.iter().collect(),
        other => vec![other],
    };
    for item in items {
        match item {
            Value::String(s) => {
                dirs.push(s == "_score");
            }
            Value::Object(m) => {
                for (k, v) in m {
                    let mut desc = k == "_score";
                    match v {
                        Value::String(o) => desc = o.eq_ignore_ascii_case("desc"),
                        Value::Object(spec) => {
                            if let Some(o) = spec.get("order").and_then(|x| x.as_str()) {
                                desc = o.eq_ignore_ascii_case("desc");
                            }
                        }
                        _ => {}
                    }
                    dirs.push(desc);
                }
            }
            _ => dirs.push(false),
        }
    }
    dirs
}

fn cmp_sort_val(a: &Value, b: &Value) -> std::cmp::Ordering {
    use std::cmp::Ordering;
    if a.is_null() && b.is_null() {
        return Ordering::Equal;
    }
    if a.is_null() {
        return Ordering::Greater;
    }
    if b.is_null() {
        return Ordering::Less;
    }
    if let (Some(fa), Some(fb)) = (a.as_f64(), b.as_f64()) {
        return fa.partial_cmp(&fb).unwrap_or(Ordering::Equal);
    }
    let sa = setting_to_string(a);
    let sb = setting_to_string(b);
    sa.cmp(&sb)
}

fn sort_merged_hits(hits: &mut [Value], body: &Value) {
    let dirs = parse_sort_dirs(body);
    hits.sort_by(|a, b| {
        if !dirs.is_empty() {
            let sa = a.get("sort").and_then(|v| v.as_array());
            let sb = b.get("sort").and_then(|v| v.as_array());
            if let (Some(sa), Some(sb)) = (sa, sb) {
                for (i, &desc) in dirs.iter().enumerate() {
                    if i < sa.len() && i < sb.len() {
                        let c = cmp_sort_val(&sa[i], &sb[i]);
                        if c != std::cmp::Ordering::Equal {
                            return if desc { c.reverse() } else { c };
                        }
                    }
                }
            }
        }
        let sca = a.get("_score").and_then(|v| v.as_f64()).unwrap_or(0.0);
        let scb = b.get("_score").and_then(|v| v.as_f64()).unwrap_or(0.0);
        if (sca - scb).abs() > 1e-12 {
            return scb.partial_cmp(&sca).unwrap_or(std::cmp::Ordering::Equal);
        }
        let ia = a.get("_index").and_then(|v| v.as_str()).unwrap_or("");
        let ib = b.get("_index").and_then(|v| v.as_str()).unwrap_or("");
        if ia != ib {
            return ia.cmp(ib);
        }
        let ida = a.get("_id").and_then(|v| v.as_str()).unwrap_or("");
        let idb = b.get("_id").and_then(|v| v.as_str()).unwrap_or("");
        ida.cmp(idb)
    });
}

fn merge_ccs_aggs(
    agg_defs: &Map<String, Value>,
    partials: &[(String, Map<String, Value>)],
) -> Map<String, Value> {
    let mut out = Map::new();
    for (agg_name, raw_def) in agg_defs {
        let Some(def) = raw_def.as_object() else {
            continue;
        };
        if let Some(terms_spec) = def.get("terms").and_then(|v| v.as_object()) {
            let is_index_field = terms_spec
                .get("field")
                .and_then(|v| v.as_str())
                .map(|f| f == "_index")
                .unwrap_or(false);
            let mut counts: HashMap<String, (Value, i64)> = HashMap::new();
            for (alias, part_aggs) in partials {
                let Some(buckets) = part_aggs
                    .get(agg_name)
                    .and_then(|v| v.get("buckets"))
                    .and_then(|v| v.as_array())
                else {
                    continue;
                };
                for b in buckets {
                    let Some(kval) = b.get("key") else {
                        continue;
                    };
                    let dc = json_int(b.get("doc_count"));
                    let key_val = if is_index_field && !alias.is_empty() {
                        Value::String(format!("{alias}:{}", setting_to_string(kval)))
                    } else {
                        kval.clone()
                    };
                    let canon = setting_to_string(&key_val);
                    let entry = counts.entry(canon).or_insert((key_val, 0));
                    entry.1 += dc;
                }
            }
            let mut list: Vec<(Value, i64)> = counts.into_values().collect();
            list.sort_by(|a, b| {
                b.1.cmp(&a.1)
                    .then_with(|| setting_to_string(&a.0).cmp(&setting_to_string(&b.0)))
            });
            let size = terms_spec
                .get("size")
                .and_then(|v| v.as_u64())
                .unwrap_or(10) as usize;
            if list.len() > size {
                list.truncate(size);
            }
            let buckets_json: Vec<Value> = list
                .into_iter()
                .map(|(k, dc)| json!({"key": k, "doc_count": dc}))
                .collect();
            out.insert(
                agg_name.clone(),
                json!({
                    "doc_count_error_upper_bound": 0,
                    "sum_other_doc_count": 0,
                    "buckets": buckets_json,
                }),
            );
        } else if def.contains_key("sum") {
            let mut total = 0.0f64;
            for (_, part_aggs) in partials {
                if let Some(v) = json_f64(part_aggs.get(agg_name).and_then(|a| a.get("value"))) {
                    total += v;
                }
            }
            out.insert(agg_name.clone(), json!({"value": total}));
        } else if def.contains_key("max") {
            let mut best: Option<f64> = None;
            for (_, part_aggs) in partials {
                if let Some(v) = json_f64(part_aggs.get(agg_name).and_then(|a| a.get("value"))) {
                    best = Some(match best {
                        Some(cur) if cur >= v => cur,
                        _ => v,
                    });
                }
            }
            out.insert(
                agg_name.clone(),
                match best {
                    Some(v) => json!({"value": v}),
                    None => json!({"value": Value::Null}),
                },
            );
        } else if def.contains_key("min") {
            let mut best: Option<f64> = None;
            for (_, part_aggs) in partials {
                if let Some(v) = json_f64(part_aggs.get(agg_name).and_then(|a| a.get("value"))) {
                    best = Some(match best {
                        Some(cur) if cur <= v => cur,
                        _ => v,
                    });
                }
            }
            out.insert(
                agg_name.clone(),
                match best {
                    Some(v) => json!({"value": v}),
                    None => json!({"value": Value::Null}),
                },
            );
        } else {
            for (_, part_aggs) in partials {
                if let Some(v) = part_aggs.get(agg_name) {
                    out.insert(agg_name.clone(), v.clone());
                    break;
                }
            }
        }
    }
    out
}

pub fn execute_ccs_search(
    store: &Store,
    req: &Req,
    spec: &str,
    body_override: Option<&Value>,
) -> Option<(u16, Value)> {
    if !spec.contains(':') {
        return None;
    }
    let remotes = remote_clusters(store);
    if remotes.is_empty() {
        return None;
    }
    let (local_targets, remote_targets) = split_ccs_targets(spec, &remotes);
    if remote_targets.is_empty() {
        return None;
    }
    if let Some(err) = validate_ccs_params(req) {
        return Some((err.status, err.to_value()));
    }

    let body_val: Value = if let Some(b) = body_override {
        b.clone()
    } else if !req.body.is_empty() {
        match serde_json::from_slice(&req.body) {
            Ok(v) => v,
            Err(e) => {
                let err = ApiError::new("json_parse_exception", &format!("{e}"), 400);
                return Some((err.status, err.to_value()));
            }
        }
    } else {
        json!({})
    };

    let orig_from = body_val
        .get("from")
        .and_then(|v| v.as_u64())
        .or_else(|| req.param("from").and_then(|s| s.parse().ok()))
        .unwrap_or(0) as usize;
    let orig_size = body_val
        .get("size")
        .and_then(|v| v.as_u64())
        .or_else(|| req.param("size").and_then(|s| s.parse().ok()))
        .unwrap_or(10) as usize;

    let mut sub_body = body_val.clone();
    if let Some(obj) = sub_body.as_object_mut() {
        if orig_from > 0 {
            obj.insert("from".to_string(), json!(0));
            obj.insert("size".to_string(), json!(orig_from + orig_size));
        }
    }
    let sub_body_bytes = serde_json::to_vec(&sub_body).unwrap_or_else(|_| b"{}".to_vec());

    let mut total_shards = 0i64;
    let mut succ_shards = 0i64;
    let mut skip_shards = 0i64;
    let mut fail_shards = 0i64;
    let mut clusters_total = 0i64;
    let mut clusters_succ = 0i64;
    let mut clusters_skip = 0i64;
    let mut total_hits = 0i64;
    let mut max_score: Option<f64> = None;
    let mut all_hits: Vec<Value> = Vec::new();
    let mut partial_aggs: Vec<(String, Map<String, Value>)> = Vec::new();

    // Local portion
    if !local_targets.is_empty() {
        clusters_total += 1;
        let local_spec = local_targets.join(",");
        let o = shared::parse_resolve_params(req, shared::ResolveOpts2::default());
        let names = match shared::resolve_spec2(store, &local_spec, &o) {
            Ok(n) => n,
            Err(e) => return Some((e.status, e.to_value())),
        };
        let mut sub_req = Req {
            method: "POST".to_string(),
            path: format!("/{local_spec}/_search"),
            query: req
                .query
                .iter()
                .filter(|(k, _)| {
                    k != "ccs_minimize_roundtrips"
                        && k != "num_reduce_phases"
                        && k != "from"
                        && k != "size"
                })
                .cloned()
                .collect(),
            headers: HeaderMap::new(),
            body: sub_body_bytes.clone(),
            cancel: Arc::new(AtomicBool::new(false)),
            index_access: req.index_access.clone(),
        };
        if orig_from > 0 {
            sub_req.query.push(("from".to_string(), "0".to_string()));
            sub_req
                .query
                .push(("size".to_string(), (orig_from + orig_size).to_string()));
        }
        match crate::http::search::run_search(store, &local_spec, &names, &sub_body, &sub_req) {
            Ok(v) => {
                clusters_succ += 1;
                if let Some(sh) = v.get("_shards") {
                    total_shards += json_int(sh.get("total"));
                    succ_shards += json_int(sh.get("successful"));
                    skip_shards += json_int(sh.get("skipped"));
                    fail_shards += json_int(sh.get("failed"));
                }
                if let Some(hits_obj) = v.get("hits") {
                    total_hits += json_int(hits_obj.get("total").and_then(|t| t.get("value")));
                    if let Some(ms) = json_f64(hits_obj.get("max_score")) {
                        max_score = Some(max_score.map_or(ms, |cur| cur.max(ms)));
                    }
                    if let Some(arr) = hits_obj.get("hits").and_then(|h| h.as_array()) {
                        all_hits.extend(arr.iter().cloned());
                    }
                }
                if let Some(aggs) = v.get("aggregations").and_then(|a| a.as_object()) {
                    partial_aggs.push((String::new(), aggs.clone()));
                }
            }
            Err(e) => return Some((e.status, e.to_value())),
        }
    }

    // Remote portions
    let qs = build_query_string(
        &req.query,
        &["ccs_minimize_roundtrips", "num_reduce_phases", "from", "size"],
    );
    let minimize_rt = ccs_minimize_roundtrips(req);

    for (alias, indices) in &remote_targets {
        let Some(cfg) = remotes.get(alias) else {
            continue;
        };
        clusters_total += 1;
        let Some(http_addr) = resolve_remote_http_addr(cfg) else {
            if cfg.skip_unavailable {
                clusters_skip += 1;
                continue;
            }
            return Some((500, connect_transport_err(cfg)));
        };
        let remote_spec = indices.join(",");
        let path_q = format!("/{remote_spec}/_search{qs}");
        let Some((status, resp_bytes)) =
            crate::cluster::remote_http_request(&http_addr, "POST", &path_q, &sub_body_bytes)
        else {
            if cfg.skip_unavailable {
                clusters_skip += 1;
                continue;
            }
            return Some((500, connect_transport_err(cfg)));
        };
        let resp_val: Value = serde_json::from_slice(&resp_bytes).unwrap_or_else(|_| json!({}));
        if status >= 400 {
            return Some((status, resp_val));
        }
        clusters_succ += 1;
        if let Some(sh) = resp_val.get("_shards") {
            total_shards += json_int(sh.get("total"));
            succ_shards += json_int(sh.get("successful"));
            skip_shards += json_int(sh.get("skipped"));
            fail_shards += json_int(sh.get("failed"));
        }
        if let Some(hits_obj) = resp_val.get("hits") {
            total_hits += json_int(hits_obj.get("total").and_then(|t| t.get("value")));
            if let Some(ms) = json_f64(hits_obj.get("max_score")) {
                max_score = Some(max_score.map_or(ms, |cur| cur.max(ms)));
            }
            if let Some(arr) = hits_obj.get("hits").and_then(|h| h.as_array()) {
                let mut cloned = arr.clone();
                prefix_hit_indices(&mut cloned, alias);
                all_hits.extend(cloned);
            }
        }
        if let Some(aggs) = resp_val.get("aggregations").and_then(|a| a.as_object()) {
            partial_aggs.push((alias.clone(), aggs.clone()));
        }
    }

    sort_merged_hits(&mut all_hits, &body_val);
    let sliced: Vec<Value> = if orig_from >= all_hits.len() || orig_size == 0 {
        vec![]
    } else {
        let end = (orig_from + orig_size).min(all_hits.len());
        all_hits[orig_from..end].to_vec()
    };

    let mut out = json!({
        "took": 1,
        "timed_out": false,
        "_shards": {
            "total": total_shards,
            "successful": succ_shards,
            "skipped": skip_shards,
            "failed": fail_shards,
        },
        "_clusters": {
            "total": clusters_total,
            "successful": clusters_succ,
            "skipped": clusters_skip,
        },
        "hits": {
            "total": {"value": total_hits, "relation": "eq"},
            "max_score": match max_score {
                Some(ms) => json!(ms),
                None => Value::Null,
            },
            "hits": sliced,
        },
    });

    if minimize_rt {
        if let Some(obj) = out.as_object_mut() {
            obj.insert("num_reduce_phases".to_string(), json!(3));
        }
    }

    if let Some(agg_defs) = body_val
        .get("aggs")
        .or_else(|| body_val.get("aggregations"))
        .and_then(|v| v.as_object())
    {
        if !agg_defs.is_empty() {
            let merged_aggs = merge_ccs_aggs(agg_defs, &partial_aggs);
            if let Some(obj) = out.as_object_mut() {
                obj.insert("aggregations".to_string(), Value::Object(merged_aggs));
            }
        }
    }

    Some((200, out))
}

pub fn handle_ccs_search(store: &Store, req: &Req, spec: &str) -> Option<Response> {
    let (status, val) = execute_ccs_search(store, req, spec, None)?;
    Some(json_response(status, val))
}

pub fn handle_ccs_count(store: &mut Store, req: &Req, spec: &str) -> Option<Response> {
    if !spec.contains(':') {
        return None;
    }
    let remotes = remote_clusters(store);
    if remotes.is_empty() {
        return None;
    }
    let (local_targets, remote_targets) = split_ccs_targets(spec, &remotes);
    if remote_targets.is_empty() {
        return None;
    }
    if req.method != "GET" && req.method != "POST" {
        return Some(method_not_allowed(req, &["GET", "POST"]));
    }

    let mut count_total = 0i64;
    let mut sh_total = 0i64;
    let mut sh_succ = 0i64;
    let mut sh_skip = 0i64;
    let mut sh_fail = 0i64;

    if !local_targets.is_empty() {
        let local_spec = local_targets.join(",");
        let o = shared::parse_resolve_params(req, shared::ResolveOpts2::default());
        let names = match shared::resolve_spec2(store, &local_spec, &o) {
            Ok(n) => n,
            Err(e) => return Some(err_response(e)),
        };
        let body_val: Value = if req.body.is_empty() {
            json!({})
        } else {
            serde_json::from_slice(&req.body).unwrap_or_else(|_| json!({}))
        };
        let mut search_body = body_val;
        if let Some(obj) = search_body.as_object_mut() {
            obj.insert("size".to_string(), json!(0));
        }
        match crate::http::search::run_search(store, &local_spec, &names, &search_body, req) {
            Ok(v) => {
                count_total += json_int(v.get("hits").and_then(|h| h.get("total")).and_then(|t| t.get("value")));
                if let Some(sh) = v.get("_shards") {
                    sh_total += json_int(sh.get("total"));
                    sh_succ += json_int(sh.get("successful"));
                    sh_skip += json_int(sh.get("skipped"));
                    sh_fail += json_int(sh.get("failed"));
                }
            }
            Err(e) => return Some(err_response(e)),
        }
    }

    let qs = build_query_string(&req.query, &[]);
    for (alias, indices) in &remote_targets {
        let Some(cfg) = remotes.get(alias) else {
            continue;
        };
        let Some(http_addr) = resolve_remote_http_addr(cfg) else {
            if cfg.skip_unavailable {
                continue;
            }
            return Some(json_response(500, connect_transport_err(cfg)));
        };
        let remote_spec = indices.join(",");
        let path_q = format!("/{remote_spec}/_count{qs}");
        let method = if req.body.is_empty() { "GET" } else { "POST" };
        let Some((status, resp_bytes)) =
            crate::cluster::remote_http_request(&http_addr, method, &path_q, &req.body)
        else {
            if cfg.skip_unavailable {
                continue;
            }
            return Some(json_response(500, connect_transport_err(cfg)));
        };
        let resp_val: Value = serde_json::from_slice(&resp_bytes).unwrap_or_else(|_| json!({}));
        if status >= 400 {
            return Some(json_response(status, resp_val));
        }
        count_total += json_int(resp_val.get("count"));
        if let Some(sh) = resp_val.get("_shards") {
            sh_total += json_int(sh.get("total"));
            sh_succ += json_int(sh.get("successful"));
            sh_skip += json_int(sh.get("skipped"));
            sh_fail += json_int(sh.get("failed"));
        }
    }

    Some(json_response(
        200,
        json!({
            "count": count_total,
            "_shards": {
                "total": sh_total,
                "successful": sh_succ,
                "skipped": sh_skip,
                "failed": sh_fail,
            },
        }),
    ))
}

pub fn handle_ccs_field_caps(store: &mut Store, req: &Req, spec: &str) -> Option<Response> {
    if !spec.contains(':') {
        return None;
    }
    let remotes = remote_clusters(store);
    if remotes.is_empty() {
        return None;
    }
    let (local_targets, remote_targets) = split_ccs_targets(spec, &remotes);
    if remote_targets.is_empty() {
        return None;
    }
    if req.method != "GET" && req.method != "POST" {
        return Some(method_not_allowed(req, &["GET", "POST"]));
    }

    let mut all_indices: Vec<String> = Vec::new();
    let mut merged_fields: Map<String, Value> = Map::new();

    // Helper to merge a single field_caps response into all_indices + merged_fields.
    let mut merge_part = |alias: &str, resp_val: &Value| {
        if let Some(idxs) = resp_val.get("indices").and_then(|v| v.as_array()) {
            for idx in idxs {
                if let Some(s) = idx.as_str() {
                    let name = if alias.is_empty() {
                        s.to_string()
                    } else {
                        format!("{alias}:{s}")
                    };
                    if !all_indices.contains(&name) {
                        all_indices.push(name);
                    }
                }
            }
        }
        if let Some(fields) = resp_val.get("fields").and_then(|v| v.as_object()) {
            for (fname, ftypes) in fields {
                let Some(ft_obj) = ftypes.as_object() else {
                    continue;
                };
                let entry = merged_fields
                    .entry(fname.clone())
                    .or_insert_with(|| Value::Object(Map::new()));
                if let Some(dst_obj) = entry.as_object_mut() {
                    for (tname, tval) in ft_obj {
                        dst_obj.entry(tname.clone()).or_insert_with(|| tval.clone());
                    }
                }
            }
        }
    };

    if !local_targets.is_empty() {
        let local_spec = local_targets.join(",");
        let o = shared::parse_resolve_params(req, shared::ResolveOpts2::default());
        if let Ok(names) = shared::resolve_spec2(store, &local_spec, &o) {
            let local_val = build_local_field_caps(store, req, &names);
            merge_part("", &local_val);
        }
    }

    let qs = build_query_string(&req.query, &[]);
    for (alias, indices) in &remote_targets {
        let Some(cfg) = remotes.get(alias) else {
            continue;
        };
        let Some(http_addr) = resolve_remote_http_addr(cfg) else {
            // OpenSearch _field_caps ignores unreachable remotes.
            continue;
        };
        let remote_spec = indices.join(",");
        let path_q = format!("/{remote_spec}/_field_caps{qs}");
        let method = if req.body.is_empty() { "GET" } else { "POST" };
        let Some((status, resp_bytes)) =
            crate::cluster::remote_http_request(&http_addr, method, &path_q, &req.body)
        else {
            continue;
        };
        if status >= 400 {
            continue;
        }
        if let Ok(resp_val) = serde_json::from_slice::<Value>(&resp_bytes) {
            merge_part(alias, &resp_val);
        }
    }

    all_indices.sort();
    Some(json_response(
        200,
        json!({
            "indices": all_indices,
            "fields": merged_fields,
        }),
    ))
}

fn build_local_field_caps(store: &Store, req: &Req, names: &[String]) -> Value {
    let mut fields_param = req.param("fields").unwrap_or("").to_string();
    if fields_param.is_empty() {
        if let Ok(b) = req.json_body() {
            if let Some(f) = b.get("fields") {
                match f {
                    Value::String(s) => fields_param = s.clone(),
                    Value::Array(a) => {
                        fields_param = a
                            .iter()
                            .filter_map(|v| v.as_str())
                            .collect::<Vec<_>>()
                            .join(",");
                    }
                    _ => {}
                }
            }
        }
    }
    let pats: Vec<&str> = if fields_param.is_empty() {
        vec!["*"]
    } else {
        fields_param.split(',').map(|s| s.trim()).filter(|s| !s.is_empty()).collect()
    };
    let mut fields_out = Map::new();
    for name in names {
        let Some(idx) = store.indices.get(name) else {
            continue;
        };
        for (fname, ftype) in &idx.field_types {
            if !pats.iter().any(|p| glob_match(p, fname)) {
                continue;
            }
            let entry = fields_out
                .entry(fname.clone())
                .or_insert_with(|| Value::Object(Map::new()));
            if let Some(m) = entry.as_object_mut() {
                m.entry(ftype.clone()).or_insert_with(|| {
                    json!({
                        "type": ftype,
                        "searchable": true,
                        "aggregatable": ftype != "text",
                    })
                });
            }
        }
    }
    json!({
        "indices": names,
        "fields": fields_out,
    })
}

pub fn handle_ccs_resolve_index(store: &mut Store, req: &Req, spec: &str) -> Option<Response> {
    if !spec.contains(':') {
        return None;
    }
    let remotes = remote_clusters(store);
    if remotes.is_empty() {
        return None;
    }
    let (local_targets, remote_targets) = split_ccs_targets(spec, &remotes);
    if remote_targets.is_empty() {
        return None;
    }
    if req.method != "GET" && req.method != "HEAD" {
        return Some(method_not_allowed(req, &["GET", "HEAD"]));
    }

    let mut out_indices: Vec<Value> = Vec::new();
    let mut out_aliases: Vec<Value> = Vec::new();
    let mut out_ds: Vec<Value> = Vec::new();
    let mut seen_idx: HashSet<String> = HashSet::new();

    if !local_targets.is_empty() {
        let local_spec = local_targets.join(",");
        let mut expand = shared::default_expand();
        if let Some(v) = req.param("expand_wildcards") {
            if !v.is_empty() {
                if let Ok(set) = shared::parse_expand_wildcards(v, None) {
                    expand = set;
                }
            }
        }
        for tok in local_spec.split(',') {
            let tok = tok.trim();
            if tok.is_empty() {
                continue;
            }
            let wildcard = tok == "_all" || tok == "*" || tok.contains('*') || tok.contains('?');
            for name in shared::sorted_index_names(store) {
                let idx = &store.indices[&name];
                if wildcard {
                    if !glob_match(tok, &name) && tok != "_all" && tok != "*" {
                        continue;
                    }
                    if !shared::accept_class(idx, &expand) {
                        continue;
                    }
                } else if name != tok {
                    continue;
                }
                if seen_idx.insert(name.clone()) {
                    let mut attrs = vec!["open"];
                    if idx.closed {
                        attrs = vec!["closed"];
                    }
                    out_indices.push(json!({"name": name, "attributes": attrs}));
                }
            }
        }
    }

    let qs = build_query_string(&req.query, &[]);
    for (alias, indices) in &remote_targets {
        let Some(cfg) = remotes.get(alias) else {
            continue;
        };
        let Some(http_addr) = resolve_remote_http_addr(cfg) else {
            // _resolve/index ignores unreachable remotes.
            continue;
        };
        let remote_spec = indices.join(",");
        let path_q = format!("/_resolve/index/{remote_spec}{qs}");
        let Some((status, resp_bytes)) =
            crate::cluster::remote_http_request(&http_addr, "GET", &path_q, &[])
        else {
            continue;
        };
        if status >= 400 {
            continue;
        }
        if let Ok(resp_val) = serde_json::from_slice::<Value>(&resp_bytes) {
            if let Some(arr) = resp_val.get("indices").and_then(|v| v.as_array()) {
                for item in arr {
                    if let Some(name) = item.get("name").and_then(|v| v.as_str()) {
                        let prefixed = format!("{alias}:{name}");
                        if seen_idx.insert(prefixed.clone()) {
                            let mut cloned = item.clone();
                            if let Some(o) = cloned.as_object_mut() {
                                o.insert("name".to_string(), Value::String(prefixed));
                            }
                            out_indices.push(cloned);
                        }
                    }
                }
            }
            if let Some(arr) = resp_val.get("aliases").and_then(|v| v.as_array()) {
                for item in arr {
                    if let Some(name) = item.get("name").and_then(|v| v.as_str()) {
                        let mut cloned = item.clone();
                        if let Some(o) = cloned.as_object_mut() {
                            o.insert("name".to_string(), Value::String(format!("{alias}:{name}")));
                        }
                        out_aliases.push(cloned);
                    }
                }
            }
            if let Some(arr) = resp_val.get("data_streams").and_then(|v| v.as_array()) {
                for item in arr {
                    if let Some(name) = item.get("name").and_then(|v| v.as_str()) {
                        let mut cloned = item.clone();
                        if let Some(o) = cloned.as_object_mut() {
                            o.insert("name".to_string(), Value::String(format!("{alias}:{name}")));
                        }
                        out_ds.push(cloned);
                    }
                }
            }
        }
    }

    Some(json_response(
        200,
        json!({
            "indices": out_indices,
            "aliases": out_aliases,
            "data_streams": out_ds,
        }),
    ))
}
