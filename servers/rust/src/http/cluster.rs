use serde_json::{json, Map, Number, Value};

use crate::errors::{err_response, json_response, ApiError};
use crate::http::method_not_allowed;
use crate::http::shared::{
    err_index_not_found_named, resolve_indices, settings_to_nested, sorted_index_names,
};
use crate::jsonv::to_f64;
use crate::model::{CLUSTER_NAME, CLUSTER_UUID, Index, LUCENE_VERSION, NODE_ID, NODE_NAME, NODE_VERSION, Store, VERSION_CREATED, now_millis};
use crate::settings::settings_value_string;
use crate::http::Req;
use axum::response::Response;
use crate::calendar::civil_from_days;

pub(crate) const NODE_HOST: &str = "127.0.0.1";
const NODE_EPHEMERAL: &str = "slopensearch-ephemeral-id";
const NODE_TRANSPORT: &str = "127.0.0.1:9300";
const STATE_UUID: &str = "slopensearch-state-uuid";

pub(crate) fn node_roles() -> Value {
    json!(["cluster_manager", "data", "ingest", "remote_cluster_client"])
}

pub(crate) fn node_attributes() -> Value {
    json!({"shard_indexing_pressure_enabled": "true"})
}

/// Mirrors Go's `time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")`.
pub(crate) fn format_utc_millis(ms: i64) -> String {
    let secs = ms.div_euclid(1000);
    let millis = ms.rem_euclid(1000);
    let days = secs.div_euclid(86400);
    let rem = secs.rem_euclid(86400);
    let (y, mo, d) = civil_from_days(days);
    let hh = rem / 3600;
    let mi = (rem % 3600) / 60;
    let ss = rem % 60;
    format!(
        "{:04}-{:02}-{:02}T{:02}:{:02}:{:02}.{:03}Z",
        y, mo, d, hh, mi, ss, millis
    )
}

pub fn root_version() -> Value {
    json!({
        "distribution": "opensearch",
        "number": NODE_VERSION,
        "build_type": "tar",
        "build_hash": "0000000000000000000000000000000000000000",
        "build_date": "2026-01-01T00:00:00.000000000Z",
        "build_snapshot": false,
        "lucene_version": LUCENE_VERSION,
        "minimum_wire_compatibility_version": "2.19.0",
        "minimum_index_compatibility_version": "2.0.0",
    })
}

pub fn handle_root(_store: &mut Store, req: &Req) -> Response {
    match req.method.as_str() {
        "GET" | "HEAD" => {}
        "DELETE" => {
            return err_response(ApiError::new(
                "action_request_validation_exception",
                "Validation Failed: 1: index / indices is missing;",
                400,
            ))
        }
        "OPTIONS" => {
            let mut resp = Response::builder()
                .status(200)
                .body(axum::body::Body::empty())
                .unwrap();
            resp.headers_mut()
                .insert("allow", "DELETE,HEAD,GET".parse().unwrap());
            return resp;
        }
        _m => return method_not_allowed(req, &["DELETE", "HEAD", "GET"]),
    }
    let snap = crate::cluster::snapshot();
    let body = json!({
        "name": snap.local.name,
        "cluster_name": snap.cluster_name,
        "cluster_uuid": snap.cluster_uuid,
        "version": root_version(),
        "tagline": "The OpenSearch Project: https://opensearch.org/",
    });
    let pretty = match req.param("pretty") {
        None => true,
        Some(v) => v != "false",
    };
    let rendered = crate::resp::render_ordered_json(
        &[
            ("name", body.get("name").unwrap()),
            ("cluster_name", body.get("cluster_name").unwrap()),
            ("cluster_uuid", body.get("cluster_uuid").unwrap()),
            ("version", body.get("version").unwrap()),
            ("tagline", body.get("tagline").unwrap()),
        ],
        pretty,
    );
    Response::builder()
        .status(200)
        .header("content-type", "application/json; charset=UTF-8")
        .header("x-lite-ordered", "1")
        .body(axum::body::Body::from(rendered))
        .unwrap()
}

// ------------------------------------------------------------------- health

const HEALTH_KNOWN_PARAMS: &[&str] = &[
    "level",
    "wait_for_status",
    "wait_for_active_shards",
    "wait_for_nodes",
    "wait_for_events",
    "wait_for_no_relocating_shards",
    "wait_for_no_initializing_shards",
    "timeout",
    "cluster_manager_timeout",
    "master_timeout",
    "local",
    "human",
    "expand_wildcards",
    "ignore_unavailable",
    "allow_no_indices",
    "filter_path",
    "pretty",
    "format",
    "error_trace",
    "ensure_node_weighed_in",
];

fn validate_known_params(req: &Req, known: &[&str], req_path: &str) -> Option<ApiError> {
    let mut seen: Vec<&str> = vec![];
    for (name, _) in &req.query {
        if seen.contains(&name.as_str()) {
            continue;
        }
        seen.push(name.as_str());
        if !known.contains(&name.as_str()) {
            return Some(ApiError::new(
                "illegal_argument_exception",
                &format!(
                    "request [{}] contains unrecognized parameter: [{}]",
                    req_path, name
                ),
                400,
            ));
        }
    }
    None
}

fn parse_timeout(v: &str) -> bool {
    if v.is_empty() {
        return true;
    }
    let units: [&str; 5] = ["ms", "s", "m", "h", "d"];
    for u in units {
        if let Some(rest) = v.strip_suffix(u) {
            return rest.parse::<f64>().is_ok();
        }
    }
    v.parse::<f64>().is_ok()
}

struct ShardHealth {
    status: String,
    primary_active: bool,
    active_shards: i64,
    relocating: i64,
    initializing: i64,
    unassigned: i64,
}

pub(crate) struct IndexHealth {
    pub(crate) status: String,
    pub(crate) num_shards: i64,
    pub(crate) num_replicas: i64,
    pub(crate) active_primary: i64,
    pub(crate) active: i64,
    pub(crate) unassigned: i64,
    shards: Vec<ShardHealth>,
}

pub(crate) fn compute_index_health_alloc(store: &Store, idx: &Index) -> IndexHealth {
    let alloc = crate::http::allocation_api::index_allocation(store, idx);
    let mut h = IndexHealth {
        status: "green".to_string(),
        num_shards: alloc.num_shards as i64,
        num_replicas: alloc.num_replicas as i64,
        active_primary: 0,
        active: 0,
        unassigned: 0,
        shards: vec![],
    };
    if idx.closed {
        return h;
    }
    for copies in &alloc.shards {
        let mut sh = ShardHealth {
            status: "green".to_string(),
            primary_active: false,
            active_shards: 0,
            relocating: 0,
            initializing: 0,
            unassigned: 0,
        };
        for c in copies {
            if c.state == "STARTED" {
                sh.active_shards += 1;
                h.active += 1;
                if c.primary {
                    sh.primary_active = true;
                    h.active_primary += 1;
                }
            } else {
                sh.unassigned += 1;
                h.unassigned += 1;
            }
        }
        if !sh.primary_active {
            sh.status = "red".to_string();
        } else if sh.unassigned > 0 {
            sh.status = "yellow".to_string();
        }
        h.status = worst_status(&h.status, &sh.status);
        h.shards.push(sh);
    }
    h
}

pub(crate) fn compute_index_health(idx: &Index) -> IndexHealth {
    let data_nodes = (crate::cluster::snapshot().data_node_count() as i64).max(1);
    let mut h = IndexHealth {
        status: "green".to_string(),
        num_shards: idx.num_shards(),
        num_replicas: idx.num_replicas(),
        active_primary: 0,
        active: 0,
        unassigned: 0,
        shards: vec![],
    };
    if idx.closed {
        return h;
    }
    let assigned_replicas = h.num_replicas.min(data_nodes - 1);
    let unassigned_per_shard = h.num_replicas - assigned_replicas;
    h.active_primary = h.num_shards;
    h.active = h.num_shards * (1 + assigned_replicas);
    h.unassigned = h.num_shards * unassigned_per_shard;
    if h.unassigned > 0 {
        h.status = "yellow".to_string();
    }
    for _ in 0..h.num_shards {
        let mut sh = ShardHealth {
            status: "green".to_string(),
            primary_active: true,
            active_shards: 1 + assigned_replicas,
            relocating: 0,
            initializing: 0,
            unassigned: 0,
        };
        if unassigned_per_shard > 0 {
            sh.status = "yellow".to_string();
            sh.unassigned = unassigned_per_shard;
        }
        h.shards.push(sh);
    }
    h
}

pub(crate) fn doc_write_shards(idx: &Index) -> Value {
    let snap = crate::cluster::snapshot();
    if !snap.multi_node {
        return json!({"total": idx.num_shards(), "successful": idx.num_shards(), "failed": 0});
    }
    let dn = (snap.data_node_count() as i64).max(1);
    let total = 1 + idx.num_replicas();
    let succ = total.min(dn);
    json!({"total": total, "successful": succ, "failed": 0})
}

pub(crate) fn refresh_shard_counts(idx: &Index) -> (i64, i64) {
    let snap = crate::cluster::snapshot();
    if !snap.multi_node {
        return (idx.num_shards(), idx.num_shards());
    }
    let dn = (snap.data_node_count() as i64).max(1);
    let copies = 1 + idx.num_replicas();
    let assigned = copies.min(dn);
    (idx.num_shards() * copies, idx.num_shards() * assigned)
}

pub(crate) fn worst_status(a: &str, b: &str) -> String {
    let rank = |s: &str| match s {
        "green" => 0,
        "yellow" => 1,
        "red" => 2,
        _ => 0,
    };
    if rank(b) > rank(a) {
        b.to_string()
    } else {
        a.to_string()
    }
}

fn wait_for_nodes_satisfied(expr: &str, nodes: i64) -> bool {
    let expr = expr.trim();
    if let Some(rest) = expr.strip_prefix(">=") {
        return rest.trim().parse::<i64>().map(|n| nodes >= n).unwrap_or(false);
    }
    if let Some(rest) = expr.strip_prefix("<=") {
        return rest.trim().parse::<i64>().map(|n| nodes <= n).unwrap_or(false);
    }
    for prefix in ["le(", "ge(", "lt(", "gt("] {
        if expr.starts_with(prefix) && expr.ends_with(')') {
            let inner = &expr[prefix.len()..expr.len() - 1];
            let n = match inner.parse::<i64>() {
                Ok(n) => n,
                Err(_) => return false,
            };
            return match prefix {
                "le(" => nodes <= n,
                "ge(" => nodes >= n,
                "lt(" => nodes < n,
                "gt(" => nodes > n,
                _ => false,
            };
        }
    }
    expr.parse::<i64>().map(|n| nodes == n).unwrap_or(false)
}

fn one_decimal(v: f64) -> Value {
    format!("{:.1}", v)
        .parse::<Number>()
        .map(Value::Number)
        .unwrap_or(Value::Null)
}

pub fn handle_health(store: &mut Store, req: &Req, index_spec: &str) -> Response {
    if req.method != "GET" && req.method != "HEAD" {
        return method_not_allowed(req, &["GET"]);
    }
    if let Some(e) = validate_known_params(req, HEALTH_KNOWN_PARAMS, "/_cluster/health") {
        return err_response(e);
    }
    if req.bool_param("ensure_node_weighed_in") {
        if !req.bool_param("local") {
            return err_response(ApiError::new(
                "action_request_validation_exception",
                "Validation Failed: 1: not a local request to ensure local node commissioned or weighed in;",
                400,
            ));
        }
        if crate::http::weighted_api::is_local_node_weighed_away(store) {
            return err_response(ApiError::new(
                "node_weighed_away_exception",
                "local node is weighed away",
                421,
            ));
        }
    }
    if let Some(v) = req.param("wait_for_status") {
        if !v.is_empty() {
            let up = v.to_uppercase();
            if up != "GREEN" && up != "YELLOW" && up != "RED" {
                return err_response(ApiError::new(
                    "illegal_argument_exception",
                    &format!(
                        "No enum constant org.opensearch.cluster.health.ClusterHealthStatus.{}",
                        up
                    ),
                    400,
                ));
            }
        }
    }
    if let Some(v) = req.param("wait_for_active_shards") {
        if !v.is_empty() && v != "all" {
            let ok = v.parse::<i64>().map(|n| n >= 0).unwrap_or(false);
            if !ok {
                return err_response(ApiError::new(
                    "illegal_argument_exception",
                    &format!("cannot parse ActiveShardCount[{}]", v),
                    400,
                ));
            }
        }
    }
    if let Some(v) = req.param("wait_for_events") {
        if !v.is_empty() {
            let valid = matches!(
                v.to_lowercase().as_str(),
                "immediate" | "urgent" | "high" | "normal" | "low" | "languid"
            );
            if !valid {
                return err_response(ApiError::new(
                    "illegal_argument_exception",
                    &format!("No enum constant org.opensearch.common.Priority.{}", v.to_uppercase()),
                    400,
                ));
            }
        }
    }
    if !parse_timeout(req.param("timeout").unwrap_or("")) {
        return err_response(ApiError::new(
            "illegal_argument_exception",
            &format!("failed to parse [{}]", req.param("timeout").unwrap_or("")),
            400,
        ));
    }

    let level = req.param("level").unwrap_or("").to_string();
    let include_indices = level == "indices" || level == "shards";
    let mut missing = false;
    let mut indices: Vec<&Index> = vec![];
    let ignore_unavailable = req.param("ignore_unavailable") == Some("true");
    let allow_no_indices = req.param("allow_no_indices") == Some("true");
    if !index_spec.is_empty() {
        match resolve_indices(store, index_spec, true, true, true) {
            Ok(v) => indices = v,
            Err(_) => {
                missing = true;
                if ignore_unavailable || allow_no_indices {
                    missing = false;
                    indices = vec![];
                }
            }
        }
    } else {
        indices = resolve_indices(store, "*", false, true, false).unwrap_or_default();
    }

    let mut status = "green".to_string();
    let mut total_prim: i64 = 0;
    let mut total_active: i64 = 0;
    let mut total_unassigned: i64 = 0;
    if missing {
        status = "red".to_string();
    }
    let mut per_index: Vec<(String, IndexHealth)> = vec![];
    for idx in &indices {
        let h = compute_index_health_alloc(store, idx);
        status = worst_status(&status, &h.status);
        total_prim += h.active_primary;
        total_active += h.active;
        total_unassigned += h.unassigned;
        per_index.push((idx.name.clone(), h));
    }

    let mut timed_out = missing;
    if !missing {
        if let Some(v) = req.param("wait_for_status") {
            if !v.is_empty() {
                let rank = |s: &str| match s {
                    "green" => 0,
                    "yellow" => 1,
                    "red" => 2,
                    _ => 0,
                };
                if rank(&status) > rank(&v.to_lowercase()) {
                    timed_out = true;
                }
            }
        }
        if let Some(v) = req.param("wait_for_active_shards") {
            if !v.is_empty() {
                if v == "all" {
                    if total_unassigned > 0 {
                        timed_out = true;
                    }
                } else if let Ok(n) = v.parse::<i64>() {
                    if n > total_active {
                        timed_out = true;
                    }
                }
            }
        }
    }
    let mut snap = crate::cluster::snapshot();
    let is_local = req.bool_param("local");
    if snap.multi_node {
        let need_nodes = req.param("wait_for_nodes").unwrap_or("");
        if (!is_local && snap.manager_id.is_empty())
            || (!need_nodes.is_empty() && !wait_for_nodes_satisfied(need_nodes, snap.nodes.len() as i64))
        {
            let wait_dur = req
                .param("timeout")
                .and_then(|t| {
                    let t = t.trim();
                    if let Some(n) = t.strip_suffix("ms") {
                        n.parse::<u64>().ok().map(std::time::Duration::from_millis)
                    } else if let Some(n) = t.strip_suffix('s') {
                        n.parse::<u64>().ok().map(std::time::Duration::from_secs)
                    } else {
                        None
                    }
                })
                .map(|d| d.min(std::time::Duration::from_secs(5)))
                .unwrap_or_else(|| std::time::Duration::from_secs(5));
            let deadline = std::time::Instant::now() + wait_dur;
            while std::time::Instant::now() < deadline {
                std::thread::sleep(std::time::Duration::from_millis(100));
                snap = crate::cluster::snapshot();
                if (is_local || !snap.manager_id.is_empty())
                    && (need_nodes.is_empty() || wait_for_nodes_satisfied(need_nodes, snap.nodes.len() as i64))
                {
                    break;
                }
            }
        }
        if !is_local && snap.manager_id.is_empty() {
            return json_response(
                503,
                json!({
                    "error": {
                        "root_cause": [{"type": "cluster_manager_not_discovered_exception", "reason": Value::Null}],
                        "type": "cluster_manager_not_discovered_exception",
                        "reason": Value::Null,
                    },
                    "status": 503,
                }),
            );
        }
        if is_local && snap.manager_id.is_empty() {
            status = "red".to_string();
        }
    }
    if !missing {
        if let Some(v) = req.param("wait_for_nodes") {
            if !v.is_empty() && !wait_for_nodes_satisfied(v, snap.nodes.len() as i64) {
                timed_out = true;
            }
        }
    }

    let total = total_active + total_unassigned;
    let pct = if total > 0 {
        total_active as f64 / total as f64 * 100.0
    } else {
        100.0
    };
    let discovered = !snap.manager_id.is_empty();

    let mut body = Map::new();
    body.insert("cluster_name".into(), json!(snap.cluster_name));
    body.insert("status".into(), json!(status));
    body.insert("timed_out".into(), json!(timed_out));
    body.insert("number_of_nodes".into(), json!(snap.nodes.len()));
    body.insert("number_of_data_nodes".into(), json!(snap.data_node_count()));
    body.insert("discovered_master".into(), json!(discovered));
    body.insert("discovered_cluster_manager".into(), json!(discovered));
    body.insert("active_primary_shards".into(), json!(total_prim));
    body.insert("active_shards".into(), json!(total_active));
    body.insert("relocating_shards".into(), json!(0));
    body.insert("initializing_shards".into(), json!(0));
    body.insert("unassigned_shards".into(), json!(total_unassigned));
    body.insert("delayed_unassigned_shards".into(), json!(0));
    body.insert("number_of_pending_tasks".into(), json!(0));
    body.insert("number_of_in_flight_fetch".into(), json!(0));
    body.insert("task_max_waiting_in_queue_millis".into(), json!(0));
    body.insert("active_shards_percent_as_number".into(), one_decimal(pct));
    if req.bool_param("human") {
        body.insert("task_max_waiting_in_queue".into(), json!("0s"));
    }
    if include_indices {
        let mut out = Map::new();
        for (name, h) in &per_index {
            let mut entry = Map::new();
            entry.insert("status".into(), json!(h.status));
            entry.insert("number_of_shards".into(), json!(h.num_shards));
            entry.insert("number_of_replicas".into(), json!(h.num_replicas));
            entry.insert("active_primary_shards".into(), json!(h.active_primary));
            entry.insert("active_shards".into(), json!(h.active));
            entry.insert("relocating_shards".into(), json!(0));
            entry.insert("initializing_shards".into(), json!(0));
            entry.insert("unassigned_shards".into(), json!(h.unassigned));
            if level == "shards" {
                let mut shards = Map::new();
                for (i, sh) in h.shards.iter().enumerate() {
                    shards.insert(
                        i.to_string(),
                        json!({
                            "status": sh.status,
                            "primary_active": sh.primary_active,
                            "active_shards": sh.active_shards,
                            "relocating_shards": sh.relocating,
                            "initializing_shards": sh.initializing,
                            "unassigned_shards": sh.unassigned,
                        }),
                    );
                }
                entry.insert("shards".into(), Value::Object(shards));
            }
            out.insert(name.clone(), Value::Object(entry));
        }
        body.insert("indices".into(), Value::Object(out));
    }
    let code = if timed_out { 408 } else { 200 };
    json_response(code, Value::Object(body))
}

// -------------------------------------------------------------------- state

fn state_nodes() -> Value {
    let snap = crate::cluster::snapshot();
    let mut out = Map::new();
    for n in &snap.nodes {
        let mut attrs = node_attributes();
        if let Some(obj) = attrs.as_object_mut() {
            for (k, v) in &n.attrs {
                obj.insert(k.clone(), json!(v));
            }
        }
        let taddr = if n.transport_addr.is_empty() {
            NODE_TRANSPORT.to_string()
        } else {
            n.transport_addr.clone()
        };
        out.insert(
            n.id.clone(),
            json!({
                "name": n.name,
                "ephemeral_id": NODE_EPHEMERAL,
                "transport_address": taddr,
                "attributes": attrs,
                "roles": n.roles,
                "version": NODE_VERSION,
            }),
        );
    }
    Value::Object(out)
}

pub fn handle_cluster_state(
    store: &mut Store,
    req: &Req,
    metrics: &str,
    index_spec: &str,
) -> Response {
    if req.method != "GET" && req.method != "HEAD" {
        return method_not_allowed(req, &["GET"]);
    }
    let mut requested: Vec<String> = vec![];
    let metrics = if metrics.is_empty() { "_all" } else { metrics };
    if metrics == "_all" {
        for m in [
            "version",
            "master_node",
            "cluster_manager_node",
            "nodes",
            "metadata",
            "routing_table",
            "routing_nodes",
            "blocks",
        ] {
            requested.push(m.to_string());
        }
    } else {
        for m in metrics.split(',') {
            requested.push(m.to_string());
        }
    }
    let want = |m: &str| requested.iter().any(|r| r == m);

    let mut resp_headers: Vec<(&str, String)> = vec![];
    if want("master_node") {
        resp_headers.push((
            "warning",
            "299 OpenSearch-3.9.0-00000000 \"[cluster_manager_node] is deprecated\"".to_string(),
        ));
    }

    let snap = crate::cluster::snapshot();
    let mut body = Map::new();
    body.insert("cluster_name".into(), json!(snap.cluster_name));
    body.insert("cluster_uuid".into(), json!(snap.cluster_uuid));
    if want("version") {
        body.insert("version".into(), json!(store.state_version));
        body.insert("state_uuid".into(), json!(STATE_UUID));
    }
    if want("master_node") {
        body.insert("master_node".into(), json!(snap.manager_id));
    }
    if want("cluster_manager_node") {
        body.insert("cluster_manager_node".into(), json!(snap.manager_id));
    }
    if want("nodes") {
        body.insert("nodes".into(), state_nodes());
    }
    let indices: Vec<&Index> = if !index_spec.is_empty() {
        resolve_indices(store, index_spec, false, true, true).unwrap_or_default()
    } else {
        resolve_indices(store, "*", false, true, false).unwrap_or_default()
    };
    if want("metadata") {
        body.insert("metadata".into(), build_state_metadata(store, &indices));
    }
    if want("routing_table") {
        body.insert("routing_table".into(), build_routing_table(store, &indices));
    }
    if want("routing_nodes") {
        body.insert("routing_nodes".into(), build_routing_nodes(store, &indices));
    }
    if want("blocks") {
        body.insert("blocks".into(), build_blocks(&indices));
    }
    let mut resp = json_response(200, Value::Object(body));
    for (k, v) in resp_headers {
        resp.headers_mut().insert(
            axum::http::HeaderName::from_bytes(k.as_bytes()).unwrap(),
            v.parse().unwrap(),
        );
    }
    resp
}

fn build_state_metadata(store: &Store, indices: &[&Index]) -> Value {
    let mut idx_map = Map::new();
    for idx in indices {
        let state = if idx.closed { "close" } else { "open" };
        let mut aliases = Map::new();
        for (name, def) in &idx.aliases {
            aliases.insert(name.clone(), def.clone());
        }
        let mut prim_terms = Map::new();
        for sh in 0..idx.num_shards().max(0) as usize {
            prim_terms.insert(
                sh.to_string(),
                json!(store.shard_primary_term(&idx.name, sh)),
            );
        }
        idx_map.insert(
            idx.name.clone(),
            json!({
                "version": 1,
                "mapping_version": idx.mapping_version,
                "settings_version": 1,
                "aliases_version": 1,
                "routing_num_shards": 1,
                "state": state,
                "settings": index_settings_for_metadata(idx),
                "mappings": mappings_for_metadata(idx),
                "aliases": Value::Object(aliases),
                "primary_terms": Value::Object(prim_terms),
            }),
        );
    }
    let snap = crate::cluster::snapshot();
    let mut meta = Map::new();
    meta.insert("cluster_uuid".into(), json!(snap.cluster_uuid));
    meta.insert(
        "cluster_coordination".into(),
        json!({
            "term": snap.term,
            "last_committed_config": snap.last_committed_config,
            "last_accepted_config": snap.last_accepted_config,
            "voting_config_exclusions": snap.voting_config_exclusions,
        }),
    );
    meta.insert("templates".into(), json!({}));
    meta.insert("indices".into(), Value::Object(idx_map));
    if store.weighted_init && !store.weighted_weights.is_empty() && !store.weighted_attr.is_empty()
    {
        let mut wmap = Map::new();
        for (k, &v) in &store.weighted_weights {
            wmap.insert(k.clone(), json!(v));
        }
        meta.insert(
            "weighted_shard_routing".into(),
            json!({
                "awareness": { store.weighted_attr.clone(): Value::Object(wmap) },
                "_version": store.weighted_version,
            }),
        );
    }
    if !store.decom_attr.is_empty() && !store.decom_value.is_empty() && !store.decom_status.is_empty() {
        meta.insert(
            "decommissionedAttribute".into(),
            json!({
                "awareness": { store.decom_attr.clone(): store.decom_value.clone() },
                "status": store.decom_status.to_lowercase(),
                "requestID": store.decom_req_id.clone(),
            }),
        );
    }
    Value::Object(meta)
}

fn index_settings_for_metadata(idx: &Index) -> Value {
    let mut inner = Map::new();
    inner.insert(
        "number_of_shards".into(),
        json!(idx.num_shards().to_string()),
    );
    inner.insert(
        "number_of_replicas".into(),
        json!(idx.num_replicas().to_string()),
    );
    inner.insert("provided_name".into(), json!(idx.name));
    inner.insert(
        "creation_date".into(),
        json!(idx.creation_date.to_string()),
    );
    inner.insert("uuid".into(), json!(idx.uuid));
    inner.insert("version".into(), json!({"created": VERSION_CREATED}));
    for (k, v) in &idx.settings {
        if let Value::Object(m) = v {
            if k != "index" {
                for (k2, v2) in m {
                    inner.insert(k2.clone(), json!(settings_value_string(v2)));
                }
                continue;
            }
        }
        let key = k.strip_prefix("index.").unwrap_or(k);
        if key != "index" {
            inner.insert(key.to_string(), json!(settings_value_string(v)));
        }
    }
    json!({"index": Value::Object(inner)})
}

fn mappings_for_metadata(idx: &Index) -> Value {
    let props = idx
        .mappings
        .get("properties")
        .and_then(|p| p.as_object())
        .cloned()
        .unwrap_or_default();
    json!({"_doc": {"properties": Value::Object(props)}})
}

fn build_routing_table(store: &Store, indices: &[&Index]) -> Value {
    let mut idx_map = Map::new();
    for idx in indices {
        let mut shards = Map::new();
        if !idx.closed {
            let alloc = crate::http::allocation_api::index_allocation(store, idx);
            for (i, sh_copies) in alloc.shards.iter().enumerate() {
                let mut copies: Vec<Value> = vec![];
                for c in sh_copies {
                    if c.state == "STARTED" {
                        copies.push(json!({
                            "index": idx.name,
                            "shard": i,
                            "primary": c.primary,
                            "state": "STARTED",
                            "node": c.node_id,
                            "allocation_id": {"id": c.node_id},
                            "recovery_source": {"type": "PEER"},
                            "unassigned_info": Value::Null,
                        }));
                    } else {
                        let reason = if c.unassigned_reason.is_empty() {
                            "INDEX_CREATED"
                        } else {
                            c.unassigned_reason.as_str()
                        };
                        copies.push(json!({
                            "index": idx.name,
                            "shard": i,
                            "primary": c.primary,
                            "state": "UNASSIGNED",
                            "node": Value::Null,
                            "allocation_id": {"id": ""},
                            "recovery_source": {"type": "PEER"},
                            "unassigned_info": {
                                "reason": reason,
                                "at": format_utc_millis(idx.creation_date),
                                "last_allocation_status": "no_valid_shard_copy",
                            },
                        }));
                    }
                }
                shards.insert(i.to_string(), Value::Array(copies));
            }
        }
        idx_map.insert(idx.name.clone(), json!({"shards": Value::Object(shards)}));
    }
    json!({"indices": Value::Object(idx_map)})
}

fn build_routing_nodes(store: &Store, indices: &[&Index]) -> Value {
    let snap = crate::cluster::snapshot();
    let mut by_node: Map<String, Value> = Map::new();
    for n in &snap.nodes {
        by_node.insert(n.id.clone(), Value::Array(vec![]));
    }
    let mut unassigned: Vec<Value> = vec![];
    for idx in indices {
        if idx.closed {
            continue;
        }
        let alloc = crate::http::allocation_api::index_allocation(store, idx);
        for (i, sh_copies) in alloc.shards.iter().enumerate() {
            for c in sh_copies {
                if c.state == "STARTED" {
                    let entry = by_node
                        .entry(c.node_id.clone())
                        .or_insert_with(|| Value::Array(vec![]));
                    if let Value::Array(arr) = entry {
                        arr.push(json!({
                            "index": idx.name, "shard": i, "primary": c.primary, "state": "STARTED", "node": c.node_id,
                        }));
                    }
                } else {
                    unassigned.push(json!({
                        "index": idx.name, "shard": i, "primary": c.primary, "state": "UNASSIGNED", "node": Value::Null,
                    }));
                }
            }
        }
    }
    json!({
        "nodes": Value::Object(by_node),
        "unassigned": unassigned,
    })
}

fn build_blocks(indices: &[&Index]) -> Value {
    let mut blocks = Map::new();
    for idx in indices {
        if idx.closed {
            blocks.insert(
                idx.name.clone(),
                json!({
                    "4": {
                        "description": "index closed",
                        "retryable": false,
                        "levels": ["read", "write"],
                    }
                }),
            );
        }
    }
    json!({"indices": Value::Object(blocks)})
}

// -------------------------------------------------------------------- stats

pub fn handle_cluster_stats(store: &mut Store, req: &Req, _node_spec: &str) -> Response {
    if req.method != "GET" && req.method != "HEAD" {
        return method_not_allowed(req, &["GET"]);
    }
    let names: Vec<String> = resolve_indices(store, "*", false, true, false)
        .map(|v| v.iter().map(|i| i.name.clone()).collect())
        .unwrap_or_default();
    let mut open: i64 = 0;
    let mut field_types: std::collections::BTreeMap<String, i64> = std::collections::BTreeMap::new();
    let mut doc_count: i64 = 0;
    for name in &names {
        let idx = match store.indices.get_mut(name) {
            Some(i) => i,
            None => continue,
        };
        if idx.closed {
            continue;
        }
        open += 1;
        doc_count += idx.docs.len() as i64;
        idx.ensure_field_types();
        for ft in idx.field_types.values() {
            *field_types.entry(ft.clone()).or_insert(0) += 1;
        }
    }
    let mut ft_list: Vec<Value> = vec![];
    for (name, count) in &field_types {
        ft_list.push(json!({"name": name, "count": count, "index_count": 1}));
    }
    ft_list.sort_by(|a, b| {
        a.get("name")
            .and_then(|v| v.as_str())
            .cmp(&b.get("name").and_then(|v| v.as_str()))
    });

    let body = json!({
        "_nodes": {"total": 1, "successful": 1, "failed": 0},
        "cluster_name": CLUSTER_NAME,
        "cluster_uuid": CLUSTER_UUID,
        "timestamp": now_millis(),
        "status": "green",
        "indices": {
            "count": open,
            "shards": {
                "total": open,
                "primaries": open,
                "replication": 0,
                "index": {"shards": {"min": open, "max": open, "avg": open}},
            },
            "docs": {"count": doc_count, "deleted": 0},
            "store": {"size_in_bytes": 0, "reserved_in_bytes": 0},
            "fielddata": {"memory_size_in_bytes": 0, "evictions": 0},
            "query_cache": {
                "memory_size_in_bytes": 0, "total_count": 0, "hit_count": 0,
                "miss_count": 0, "cache_size": 0, "cache_count": 0, "evictions": 0,
            },
            "completion": {"size_in_bytes": 0},
            "segments": {
                "count": open, "memory_in_bytes": 0, "terms_memory_in_bytes": 0,
                "stored_fields_memory_in_bytes": 0, "term_vectors_memory_in_bytes": 0,
                "norms_memory_in_bytes": 0, "points_memory_in_bytes": 0,
                "doc_values_memory_in_bytes": 0, "index_writer_memory_in_bytes": 0,
                "version_map_memory_in_bytes": 0, "fixed_bit_set_memory_in_bytes": 0,
            },
            "mappings": {"field_types": ft_list},
            "analysis": {
                "char_filter_types": [], "tokenizer_types": [], "filter_types": [],
                "analyzer_types": [], "built_in_char_filters": [], "built_in_tokenizers": [],
                "built_in_filters": [], "built_in_analyzers": [],
            },
        },
        "nodes": {
            "count": {"total": 1, "data": 1, "cluster_manager": 1, "ingest": 1},
            "versions": [NODE_VERSION],
            "os": {
                "available_processors": 8, "allocated_processors": 8,
                "names": [], "pretty_names": [],
                "mem": {"total_in_bytes": 1},
            },
            "process": {
                "cpu": {"percent": 0},
                "open_file_descriptors": {"min": 0, "max": 0, "avg": 0},
            },
            "jvm": {
                "max_uptime_in_millis": 1, "versions": [],
                "mem": {"heap_used_in_bytes": 1, "heap_max_in_bytes": 1},
                "threads": 1,
            },
            "fs": {"total_in_bytes": 1, "free_in_bytes": 1, "available_in_bytes": 1},
            "plugins": [],
        },
    });
    json_response(200, body)
}

// ---------------------------------------------------------- cluster settings

const CLUSTER_SETTING_PREFIXES: &[&str] = &[
    "cluster.",
    "indices.",
    "index.",
    "search.",
    "discovery.",
    "node.",
    "action.",
    "gateway.",
    "http.",
    "transport.",
    "thread_pool.",
    "path.",
    "bootstrap.",
    "script.",
    "snapshot.",
    "repositories.",
    "ingest.",
    "plugins.",
];

const CLUSTER_SETTING_EXACT: &[&str] = &[
    "cluster.name",
    "discovery.type",
    "node.name",
    "node.roles",
    "search.max_open_scroll_context",
    "indices.query.bool.max_clause_count",
    "search.max_keep_alive",
    "indices.recovery.max_bytes_per_sec",
    "cluster.max_shards_per_node",
    "cluster.routing.allocation.enable",
];

const KNOWN_CLUSTER_SUB_PREFIXES: &[&str] = &[
    "cluster.routing.",
    "cluster.blocks.",
    "cluster.indices.",
    "cluster.remote.",
    "cluster.metadata.",
    "cluster.decommission.",
    "cluster.persistent.",
    "cluster.search.",
    "cluster.fault_detection.",
    "cluster.election.",
    "cluster.follower_lag.",
    "cluster.no_cluster_manager_block",
    "cluster.no_master_block",
    "cluster.auto_shrink_voting_configuration",
];

fn is_known_cluster_setting(key: &str) -> bool {
    if CLUSTER_SETTING_EXACT.contains(&key) {
        return true;
    }
    if key.starts_with("index.") {
        return false;
    }
    if key.starts_with("cluster.") {
        return KNOWN_CLUSTER_SUB_PREFIXES
            .iter()
            .any(|p| key.starts_with(p));
    }
    CLUSTER_SETTING_PREFIXES.iter().any(|p| key.starts_with(p))
}

fn cluster_defaults_for() -> Map<String, Value> {
    let mut d = Map::new();
    d.insert("cluster.name".into(), json!(CLUSTER_NAME));
    d.insert("discovery.type".into(), json!("single-node"));
    d.insert("search.max_open_scroll_context".into(), json!("500"));
    d.insert(
        "indices.query.bool.max_clause_count".into(),
        json!("1024"),
    );
    d.insert("search.max_keep_alive".into(), json!("24h"));
    d.insert(
        "node.roles".into(),
        json!(["ingest", "remote_cluster_client", "data", "cluster_manager"]),
    );
    d.insert("cluster.max_shards_per_node".into(), json!("1000"));
    d.insert("node.name".into(), json!(NODE_NAME));
    d.insert("script.painless.regex.enabled".into(), json!("limited"));
    d.insert(
        "script.painless.regex.limit-factor".into(),
        json!(crate::painless::regex::LIMIT_FACTOR.to_string()),
    );
    d.insert("script.max_size_in_bytes".into(), json!("65535"));
    d
}

fn flatten_map(prefix: &str, v: &Value, out: &mut Map<String, Value>) {
    if let Value::Object(m) = v {
        for (k, val) in m {
            flatten_map(&format!("{}{}.", prefix, k), val, out);
        }
        return;
    }
    let key = prefix.strip_suffix('.').unwrap_or(prefix);
    out.insert(key.to_string(), v.clone());
}

pub fn handle_cluster_settings(store: &mut Store, req: &Req) -> Response {
    match req.method.as_str() {
        "GET" | "HEAD" => {
            let flat = req.bool_param("flat_settings");
            let include_defaults = req.bool_param("include_defaults");
            let mut body = Map::new();
            if flat {
                body.insert(
                    "persistent".into(),
                    Value::Object((*store.cluster_persistent).clone()),
                );
                body.insert(
                    "transient".into(),
                    Value::Object(store.cluster_transient.clone()),
                );
            } else {
                body.insert(
                    "persistent".into(),
                    settings_to_nested(&store.cluster_persistent),
                );
                body.insert(
                    "transient".into(),
                    settings_to_nested(&store.cluster_transient),
                );
            }
            if include_defaults {
                let mut defs = cluster_defaults_for();
                for k in store.cluster_persistent.keys() {
                    defs.remove(k);
                }
                for k in store.cluster_transient.keys() {
                    defs.remove(k);
                }
                if flat {
                    body.insert("defaults".into(), Value::Object(defs));
                } else {
                    body.insert("defaults".into(), settings_to_nested(&defs));
                }
            }
            json_response(200, Value::Object(body))
        }
        "PUT" => handle_cluster_settings_put(store, req),
        _ => method_not_allowed(req, &["PUT", "GET"]),
    }
}

fn handle_cluster_settings_put(store: &mut Store, req: &Req) -> Response {
    let ctype = req
        .headers
        .get("content-type")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_string();
    if req.body.is_empty() {
        return err_response(ApiError::new(
            "parse_exception",
            "request body is required",
            400,
        ));
    }
    let base = ctype.split(';').next().unwrap_or("").trim().to_string();
    let body: Option<Map<String, Value>> = match base.as_str() {
        "application/json" | "application/x-ndjson" => match serde_json::from_slice::<Value>(&req.body)
        {
            Ok(Value::Object(m)) => Some(m),
            Ok(_) => {
                return err_response(ApiError::new(
                    "json_parse_exception",
                    "cannot deserialize value of type map",
                    400,
                ))
            }
            Err(e) => {
                return err_response(ApiError::new(
                    "json_parse_exception",
                    &e.to_string(),
                    400,
                ))
            }
        },
        // a YAML body the HTTP layer could not transcode to JSON
        "application/yaml" | "application/x-yaml" | "text/yaml" => {
            let reason = crate::http::xcontent::yaml_to_json(&req.body).err().unwrap_or_default();
            return err_response(ApiError::new("json_parse_exception", &reason, 400));
        }
        _ => None,
    };

    let persistent_raw = body.as_ref().and_then(|b| b.get("persistent")).cloned();
    let transient_raw = body.as_ref().and_then(|b| b.get("transient")).cloned();
    let non_empty = |v: &Option<Value>| matches!(v, Some(Value::Object(m)) if !m.is_empty());
    if !non_empty(&persistent_raw) && !non_empty(&transient_raw) {
        return err_response(ApiError::new(
            "action_request_validation_exception",
            "Validation Failed: 1: no settings to update;",
            400,
        ));
    }
    let old_enable = crate::http::allocation_api::cluster_allocation_enable(store);
    let pre_alloc: Vec<(String, crate::cluster::allocation::IndexAllocation)> =
        if old_enable == "all" {
            store
                .indices
                .values()
                .filter(|idx| !idx.closed)
                .map(|idx| {
                    (
                        idx.name.clone(),
                        crate::http::allocation_api::index_allocation(store, idx),
                    )
                })
                .collect()
        } else {
            Vec::new()
        };
    if let Err(e) = apply_cluster_settings(store, "persistent", &persistent_raw) {
        return err_response(e);
    }
    if let Err(e) = apply_cluster_settings(store, "transient", &transient_raw) {
        return err_response(e);
    }
    let new_enable = crate::http::allocation_api::cluster_allocation_enable(store);
    if old_enable == "all" && new_enable != "all" {
        for (name, alloc) in pre_alloc {
            let entry = store.alloc_overrides.entry(name).or_default();
            for (sh, copies) in alloc.shards.iter().enumerate() {
                let ov = entry.entry(sh).or_default();
                let mut reps = Vec::new();
                for c in copies {
                    if c.state == "STARTED" && !c.node_id.is_empty() {
                        if c.primary && ov.primary_node.is_empty() {
                            ov.primary_node = c.node_id.clone();
                        } else if !c.primary {
                            reps.push(c.node_id.clone());
                        }
                    }
                }
                if !reps.is_empty() && ov.replica_nodes.is_empty() {
                    ov.replica_nodes = reps;
                }
            }
        }
    }
    if new_enable == "all" {
        for m in store.alloc_overrides.values_mut() {
            for ov in m.values_mut() {
                ov.cancelled_replicas = 0;
                ov.cancel_reason.clear();
            }
        }
    }
    store.bump_state();

    let flat = req.bool_param("flat_settings");
    let mut resp = Map::new();
    resp.insert("acknowledged".into(), json!(true));
    if flat {
        resp.insert(
            "persistent".into(),
            Value::Object((*store.cluster_persistent).clone()),
        );
        resp.insert(
            "transient".into(),
            Value::Object(store.cluster_transient.clone()),
        );
    } else {
        resp.insert(
            "persistent".into(),
            settings_to_nested(&store.cluster_persistent),
        );
        resp.insert(
            "transient".into(),
            settings_to_nested(&store.cluster_transient),
        );
    }
    json_response(200, Value::Object(resp))
}

fn apply_cluster_settings(
    store: &mut Store,
    scope: &str,
    raw: &Option<Value>,
) -> Result<(), ApiError> {
    let raw_map = match raw {
        Some(Value::Object(m)) => m,
        _ => return Ok(()),
    };
    let mut candidates = Map::new();
    flatten_map("", &Value::Object(raw_map.clone()), &mut candidates);
    crate::http::ccs_api::validate_remote_cluster_settings(store, &candidates)?;
    let mut ops: Vec<(String, Option<Value>)> = vec![];
    for (key, val) in &candidates {
        if val.is_null() {
            ops.push((key.clone(), None));
            continue;
        }
        if !is_known_cluster_setting(key) {
            return Err(ApiError::new(
                "settings_exception",
                &format!("{} setting [{}], not recognized", scope, key),
                400,
            ));
        }
        if key.starts_with("cluster.remote.") && key.ends_with(".seeds") {
            let seeds = crate::http::ccs_api::parse_string_slice_setting(val);
            ops.push((
                key.clone(),
                Some(Value::Array(seeds.into_iter().map(Value::String).collect())),
            ));
            continue;
        }
        let str_val = settings_value_string(val);
        if key == "cluster.max_shards_per_node" {
            if str_val.parse::<i64>().is_err() {
                return Err(ApiError::bad(&format!(
                    "Failed to parse value [{}] for setting [cluster.max_shards_per_node]",
                    str_val
                )));
            }
        } else if key == "cluster.routing.allocation.enable" {
            let valid = matches!(
                str_val.as_str(),
                "all" | "primaries" | "new_primaries" | "none"
            );
            if !valid {
                return Err(ApiError::bad(&format!(
                    "Illegal allocation.enable value [{}]",
                    str_val.to_uppercase()
                )));
            }
        }
        ops.push((key.clone(), Some(Value::String(str_val))));
    }
    let target = if scope == "persistent" {
        &mut store.cluster_persistent
    } else {
        &mut store.cluster_transient
    };
    for (key, val) in ops {
        match val {
            None => {
                if key.contains('*') || key.contains('?') {
                    let matching: Vec<String> = target
                        .keys()
                        .filter(|k| crate::resp::glob_match(&key, k))
                        .cloned()
                        .collect();
                    for mk in matching {
                        target.remove(&mk);
                    }
                } else {
                    target.remove(&key);
                }
            }
            Some(v) => {
                target.insert(key, v);
            }
        }
    }
    Ok(())
}

// -------------------------------------------------------- allocation explain

pub fn handle_allocation_explain(store: &mut Store, req: &Req) -> Response {
    if req.method != "GET" && req.method != "POST" {
        return method_not_allowed(req, &["GET", "POST"]);
    }
    let mut body: Map<String, Value> = Map::new();
    if !req.body.is_empty() {
        match serde_json::from_slice::<Value>(&req.body) {
            Ok(Value::Object(m)) => body = m,
            Ok(_) => {
                return err_response(ApiError::new(
                    "x_content_parse_exception",
                    "cannot deserialize value of type map",
                    400,
                ))
            }
            Err(e) => {
                return err_response(ApiError::new(
                    "x_content_parse_exception",
                    &e.to_string(),
                    400,
                ))
            }
        }
    }
    for k in body.keys() {
        if !matches!(
            k.as_str(),
            "index" | "shard" | "primary" | "current_node" | "include_yes_decisions"
                | "include_disk_info"
        ) {
            return err_response(ApiError::new(
                "x_content_parse_exception",
                &format!("[1:2] [cluster/allocation/explain] unknown field [{}]", k),
                400,
            ));
        }
    }

    let mut index_name = body
        .get("index")
        .and_then(|v| v.as_str())
        .unwrap_or("")
        .to_string();
    let mut shard_num: i64 = -1;
    let mut primary = false;
    let mut has_shard = false;
    if let Some(v) = body.get("shard") {
        if let Some(f) = to_f64(v) {
            shard_num = f as i64;
        }
        has_shard = true;
    }
    if let Some(v) = body.get("primary") {
        primary = v.as_bool().unwrap_or(false);
    }
    if index_name.is_empty() {
        for name in sorted_index_names(store) {
            let idx = &store.indices[&name];
            if idx.closed {
                continue;
            }
            let alloc = crate::http::allocation_api::index_allocation(store, idx);
            let mut found = false;
            for (s_idx, copies) in alloc.shards.iter().enumerate() {
                for c in copies {
                    if c.state == "UNASSIGNED" {
                        index_name = idx.name.clone();
                        shard_num = s_idx as i64;
                        primary = c.primary;
                        has_shard = true;
                        found = true;
                        break;
                    }
                }
                if found {
                    break;
                }
            }
            if found {
                break;
            }
        }
        if index_name.is_empty() {
            return err_response(ApiError::new(
                "illegal_argument_exception",
                "unable to find any unassigned shards to explain",
                400,
            ));
        }
    }
    if !store.indices.contains_key(&index_name) {
        return err_response(err_index_not_found_named(&index_name));
    }
    if !has_shard || shard_num < 0 {
        return err_response(ApiError::new(
            "action_request_validation_exception",
            "Validation Failed: 1: shard must be specified;2: primary must be specified;",
            400,
        ));
    }
    let idx = &store.indices[&index_name];
    if shard_num >= idx.num_shards() {
        let mut e = ApiError::new(
            "shard_not_found_exception",
            &format!("no shard with id [{}]", shard_num),
            404,
        );
        e.extra = Some(Value::String(shard_num.to_string()));
        return err_response(e);
    }
    let snap = crate::cluster::snapshot();
    if snap.multi_node {
        let alloc = crate::http::allocation_api::index_allocation(store, idx);
        let cfg = crate::http::allocation_api::index_allocation_settings(store, idx);
        return json_response(
            200,
            crate::cluster::allocation::explain_unassigned(
                &snap,
                &alloc,
                shard_num as usize,
                primary,
                &cfg,
            ),
        );
    }
    if primary {
        return json_response(
            200,
            json!({
                "index": idx.name,
                "shard": shard_num,
                "primary": true,
                "current_state": "started",
                "current_node": {
                    "id": NODE_ID,
                    "name": NODE_NAME,
                    "ephemeral_id": NODE_EPHEMERAL,
                    "transport_address": NODE_TRANSPORT,
                    "attributes": node_attributes(),
                },
                "can_remain_on_current_node": "yes",
                "can_rebalance_cluster": "yes",
                "can_rebalance_to_other_node": "no",
                "rebalance_explanation": "no attempt to rebalance",
                "can_allocate": "no",
                "allocate_explanation": "the shard is already allocated",
            }),
        );
    }
    json_response(
        200,
        json!({
            "index": idx.name,
            "shard": shard_num,
            "primary": false,
            "current_state": "unassigned",
            "unassigned_info": {
                "reason": "INDEX_CREATED",
                "at": format_utc_millis(idx.creation_date),
                "last_allocation_status": "no_valid_shard_copy",
            },
            "can_allocate": "no",
            "allocate_explanation": "cannot allocate because a previous copy of the primary shard existed but can no longer be found on the nodes in the cluster",
            "node_allocation_decisions": [{
                "node_id": NODE_ID,
                "node_name": NODE_NAME,
                "transport_address": NODE_TRANSPORT,
                "node_attributes": node_attributes(),
                "node_decision": "no",
                "weight_ranking": 1,
                "deciders": [{
                    "decider": "same_shard",
                    "decision": "NO",
                    "explanation": "a copy of this shard is already allocated to this node [[%s][%d], node[%s], [P], s[STARTED]]",
                }],
            }],
        }),
    )
}

// --------------------------------------------------------------------- misc

pub(crate) fn cluster_setting_str(store: &Store, key: &str) -> String {
    for src in [&store.cluster_transient, &*store.cluster_persistent] {
        if let Some(v) = src.get(key) {
            if !v.is_null() {
                let s = settings_value_string(v);
                if !s.is_empty() {
                    return s;
                }
            }
        }
    }
    String::new()
}

pub(crate) fn cluster_max_buckets(store: &Store) -> usize {
    let v = cluster_setting_str(store, "search.max_buckets");
    v.parse::<usize>().unwrap_or(0)
}

pub(crate) fn count_agg_buckets(v: &Value) -> usize {
    match v {
        Value::Object(m) => {
            let mut n = 0usize;
            for (k, val) in m {
                if k == "buckets" {
                    match val {
                        Value::Array(arr) => {
                            n += arr.len();
                            for item in arr {
                                n += count_agg_buckets(item);
                            }
                        }
                        Value::Object(bm) => {
                            n += bm.len();
                            for item in bm.values() {
                                n += count_agg_buckets(item);
                            }
                        }
                        _ => {}
                    }
                } else {
                    n += count_agg_buckets(val);
                }
            }
            n
        }
        Value::Array(arr) => arr.iter().map(count_agg_buckets).sum(),
        _ => 0,
    }
}

pub(crate) fn auto_create_allowed(store: &Store, _name: &str) -> bool {
    let v = cluster_setting_str(store, "action.auto_create_index");
    let v = v.trim();
    if v.is_empty() || v.eq_ignore_ascii_case("true") {
        return true;
    }
    if v.eq_ignore_ascii_case("false") {
        return false;
    }
    true
}

pub fn handle_voting_config_exclusions(_store: &mut Store, req: &Req) -> Response {
    match req.method.as_str() {
        "POST" => {
            let node_name = req.param("node_name").unwrap_or("").trim();
            let node_names = req.param("node_names").unwrap_or("").trim();
            let node_ids = req.param("node_ids").unwrap_or("").trim();
            let set_count = (!node_name.is_empty() as usize)
                + (!node_names.is_empty() as usize)
                + (!node_ids.is_empty() as usize);
            if set_count != 1 {
                return err_response(ApiError::new(
                    "illegal_argument_exception",
                    "Please set node identifiers correctly. One and only one of [node_name], [node_names] and [node_ids] has to be set",
                    400,
                ));
            }
            let mut names = Vec::new();
            let mut ids = Vec::new();
            if !node_name.is_empty() {
                names.push(node_name.to_string());
            } else if !node_names.is_empty() {
                for p in node_names.split(',') {
                    let p = p.trim();
                    if !p.is_empty() {
                        names.push(p.to_string());
                    }
                }
            } else if !node_ids.is_empty() {
                for p in node_ids.split(',') {
                    let p = p.trim();
                    if !p.is_empty() {
                        ids.push(p.to_string());
                    }
                }
            }
            if let Some(cm) = crate::cluster::global() {
                cm.add_voting_exclusions(&names, &ids);
            }
            axum::response::Response::builder()
                .status(200)
                .body(axum::body::Body::empty())
                .unwrap()
        }
        "DELETE" => {
            const KNOWN: &[&str] = &[
                "wait_for_removal",
                "master_timeout",
                "cluster_manager_timeout",
                "pretty",
                "human",
                "error_trace",
                "filter_path",
            ];
            for (k, _) in &req.query {
                if !KNOWN.contains(&k.as_str()) {
                    return err_response(ApiError::new(
                        "illegal_argument_exception",
                        &format!(
                            "request [/_cluster/voting_config_exclusions] contains unrecognized parameter: [{}]",
                            k
                        ),
                        400,
                    ));
                }
            }
            let wait_for_removal = !req
                .param("wait_for_removal")
                .map(|v| v.trim().eq_ignore_ascii_case("false"))
                .unwrap_or(false);
            if let Some(cm) = crate::cluster::global() {
                if !cm.clear_voting_exclusions(wait_for_removal) {
                    return err_response(ApiError::new(
                        "timeout_exception",
                        "timed out waiting for removal of nodes; if nodes should not be removed, set waitForRemoval to false.",
                        504,
                    ));
                }
            }
            axum::response::Response::builder()
                .status(200)
                .body(axum::body::Body::empty())
                .unwrap()
        }
        _ => method_not_allowed(req, &["POST", "DELETE"]),
    }
}

pub fn handle_pending_tasks(_store: &mut Store, req: &Req) -> Response {
    if req.method != "GET" && req.method != "HEAD" {
        return method_not_allowed(req, &["GET"]);
    }
    json_response(200, json!({"tasks": []}))
}

pub fn handle_remote_info(store: &mut Store, req: &Req) -> Response {
    crate::http::ccs_api::handle_remote_info_ccs(store, req)
}

pub fn snapshot_state(_store: &mut Store) -> Value {
    Value::Object(Map::new())
}
