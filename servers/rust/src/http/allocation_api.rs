//! HTTP-layer helpers for shard allocation, auto_expand_replicas,
//! wait_for_active_shards, and POST /_cluster/reroute.

use std::collections::HashMap;

use axum::response::Response;
use serde_json::{json, Map, Value};

use crate::cluster::allocation::{
    allocate_index, expand_replicas, parse_allocation_filter, AllocationSettings, IndexAllocation,
};
use crate::cluster::{NodeInfo, Snapshot};
use crate::errors::{err_response, json_response, ApiError};
use crate::http::{method_not_allowed, Req};
use crate::model::{Index, Store};
use crate::settings::settings_value_string;

pub(crate) fn cluster_allocation_enable(store: &Store) -> String {
    for src in [&store.cluster_transient, &*store.cluster_persistent] {
        if let Some(v) = find_setting_in_map(src, "cluster.routing.allocation.enable") {
            let s = settings_value_string(v);
            if !s.is_empty() {
                return s;
            }
        }
    }
    "all".to_string()
}

fn find_setting_in_map<'a>(map: &'a Map<String, Value>, key: &str) -> Option<&'a Value> {
    if let Some(v) = map.get(key) {
        return Some(v);
    }
    let mut cur = map;
    let parts: Vec<&str> = key.split('.').collect();
    for (i, part) in parts.iter().enumerate() {
        let val = cur.get(*part)?;
        if i + 1 == parts.len() {
            return Some(val);
        }
        cur = val.as_object()?;
    }
    None
}

pub(crate) fn flatten_settings_map(
    map: &Map<String, Value>,
    prefix: &str,
    out: &mut HashMap<String, String>,
) {
    for (k, v) in map {
        let full = if prefix.is_empty() {
            k.clone()
        } else {
            format!("{}.{}", prefix, k)
        };
        if let Some(sub) = v.as_object() {
            flatten_settings_map(sub, &full, out);
        } else if !v.is_null() {
            out.insert(full, settings_value_string(v));
        }
    }
}

pub(crate) fn cluster_awareness_config(store: &Store) -> (String, Vec<String>, bool) {
    let raw_attr = crate::http::cluster::cluster_setting_str(
        store,
        "cluster.routing.allocation.awareness.attributes",
    );
    let attr = raw_attr
        .split(',')
        .map(|s| s.trim())
        .find(|s| !s.is_empty())
        .unwrap_or("")
        .to_string();
    let forced = if !attr.is_empty() {
        let key = format!("cluster.routing.allocation.awareness.force.{}.values", attr);
        crate::http::cluster::cluster_setting_str(store, &key)
            .split(',')
            .map(|s| s.trim().to_string())
            .filter(|s| !s.is_empty())
            .collect()
    } else {
        Vec::new()
    };
    let balance = crate::http::cluster::cluster_setting_str(
        store,
        "cluster.routing.allocation.awareness.balance",
    )
    .trim()
    .eq_ignore_ascii_case("true");
    (attr, forced, balance)
}

pub(crate) fn validate_awareness_balance(
    store: &Store,
    req: &Req,
    num_replicas: i64,
    auto_expand: &str,
) -> Result<(), ApiError> {
    let (attr, forced, balance) = cluster_awareness_config(store);
    if !balance || attr.is_empty() || forced.is_empty() {
        return Ok(());
    }
    let ae = auto_expand.trim().to_ascii_lowercase();
    if !ae.is_empty() && ae != "false" {
        return Ok(());
    }
    let total_copies = (1 + num_replicas.max(0)) as usize;
    if total_copies % forced.len() != 0 {
        let err_type = if req
            .headers
            .get("x-slop-forwarded")
            .and_then(|v| v.to_str().ok())
            == Some("1")
        {
            "illegal_argument_exception"
        } else {
            "validation_exception"
        };
        return Err(ApiError::new(
            err_type,
            &format!(
                "Validation Failed: 1: expected total copies needs to be a multiple of total awareness attributes [{}];",
                forced.len()
            ),
            400,
        ));
    }
    Ok(())
}

pub(crate) fn index_allocation_settings(store: &Store, idx: &Index) -> AllocationSettings {
    let mut flat = HashMap::new();
    flatten_settings_map(&idx.settings, "", &mut flat);
    let enable = cluster_allocation_enable(store);
    let mut cfg = parse_allocation_filter(&flat, &enable);
    let (aw_attr, forced_zones, aw_balance) = cluster_awareness_config(store);
    cfg.awareness_attr = aw_attr;
    cfg.forced_zones = forced_zones;
    cfg.awareness_balance = aw_balance;
    if let Some(ov) = store.alloc_overrides.get(&idx.name) {
        cfg.overrides = ov.clone();
    }
    if store.added_replicas.contains(&idx.name) {
        cfg.added_replica = true;
    }
    cfg
}

pub(crate) fn effective_replicas(idx: &Index, snap: &Snapshot) -> usize {
    if snap.multi_node {
        if let Some(v) = find_setting_in_map(&idx.settings, "index.auto_expand_replicas")
            .or_else(|| find_setting_in_map(&idx.settings, "auto_expand_replicas"))
        {
            let spec = settings_value_string(v);
            if let Some(eff) = expand_replicas(&spec, snap.data_node_count()) {
                return eff;
            }
        }
    }
    idx.num_replicas().max(0) as usize
}

pub(crate) fn apply_auto_expand_setting(idx: &mut Index) {
    let snap = crate::cluster::snapshot();
    if !snap.multi_node {
        return;
    }
    let spec = find_setting_in_map(&idx.settings, "index.auto_expand_replicas")
        .or_else(|| find_setting_in_map(&idx.settings, "auto_expand_replicas"))
        .map(settings_value_string);
    if let Some(spec) = spec {
        if let Some(eff) = expand_replicas(&spec, snap.data_node_count()) {
            idx.settings.insert(
                "index.number_of_replicas".to_string(),
                Value::String(eff.to_string()),
            );
        }
    }
}

pub(crate) fn record_alloc(store: &mut Store, name: &str) {
    if let Some(idx) = store.indices.get(name) {
        if !idx.closed {
            let alloc = index_allocation(store, idx);
            store.last_alloc.insert(name.to_string(), alloc);
        }
    }
}

pub(crate) fn on_node_left(store: &mut Store, left_node_id: &str) {
    let names: Vec<String> = store
        .indices
        .values()
        .filter(|idx| !idx.closed)
        .map(|idx| idx.name.clone())
        .collect();
    for name in names {
        if let Some(prev) = store.last_alloc.get(&name).cloned() {
            for (sh, copies) in prev.shards.iter().enumerate() {
                let mut left_primary = false;
                let mut left_replica = false;
                let mut promote_peer: Option<String> = None;
                for c in copies {
                    if c.state == "STARTED" && c.node_id == left_node_id {
                        if c.primary {
                            left_primary = true;
                        } else {
                            left_replica = true;
                        }
                    } else if c.state == "STARTED"
                        && !c.primary
                        && !c.node_id.is_empty()
                        && c.node_id != left_node_id
                        && promote_peer.is_none()
                    {
                        promote_peer = Some(c.node_id.clone());
                    }
                }
                if !left_primary && !left_replica {
                    continue;
                }
                let ov = store
                    .alloc_overrides
                    .entry(name.clone())
                    .or_default()
                    .entry(sh)
                    .or_default();
                ov.left_node_id = left_node_id.to_string();
                if left_primary {
                    if let Some(peer_id) = promote_peer {
                        ov.primary_node = peer_id.clone();
                        ov.replica_nodes
                            .retain(|rn| rn != &peer_id && rn != left_node_id);
                        store.bump_shard_primary_term(&name, sh);
                    } else if ov.primary_node == left_node_id {
                        ov.primary_node.clear();
                    }
                }
            }
        }
        if let Some(idx) = store.indices.get_mut(&name) {
            apply_auto_expand_setting(idx);
        }
        record_alloc(store, &name);
    }
}

pub(crate) fn on_node_joined(store: &mut Store, joined_node_id: &str) {
    let names: Vec<String> = store
        .indices
        .values()
        .filter(|idx| !idx.closed)
        .map(|idx| idx.name.clone())
        .collect();
    for name in names {
        if let Some(m) = store.alloc_overrides.get_mut(&name) {
            for ov in m.values_mut() {
                if ov.left_node_id == joined_node_id {
                    ov.left_node_id.clear();
                }
            }
        }
        if let Some(idx) = store.indices.get_mut(&name) {
            apply_auto_expand_setting(idx);
        }
        record_alloc(store, &name);
    }
}

pub(crate) fn index_allocation(store: &Store, idx: &Index) -> IndexAllocation {
    let snap = crate::cluster::snapshot();
    let cfg = index_allocation_settings(store, idx);
    let replicas = effective_replicas(idx, &snap);
    allocate_index(&snap, &idx.name, idx.num_shards().max(1) as usize, replicas, &cfg)
}

pub(crate) fn doc_write_shards_alloc(store: &Store, idx: &Index, shard: usize) -> Value {
    let snap = crate::cluster::snapshot();
    if !snap.multi_node {
        return json!({"total": idx.num_shards(), "successful": idx.num_shards(), "failed": 0});
    }
    let alloc = index_allocation(store, idx);
    let sh = if shard < alloc.shards.len() { shard } else { 0 };
    let mut total = 0usize;
    let mut succ = 0usize;
    for c in &alloc.shards[sh] {
        total += 1;
        if c.state == "STARTED" {
            succ += 1;
        }
    }
    json!({"total": total, "successful": succ, "failed": 0})
}

pub(crate) fn check_write_wait_for_active_shards(
    store: &Store,
    req: &Req,
    idx: &Index,
    shard: usize,
) -> Result<(), ApiError> {
    let snap = crate::cluster::snapshot();
    if !snap.multi_node {
        return Ok(());
    }
    let spec = req
        .param("wait_for_active_shards")
        .filter(|s| !s.is_empty())
        .map(|s| s.to_string())
        .or_else(|| {
            find_setting_in_map(&idx.settings, "index.write.wait_for_active_shards")
                .map(settings_value_string)
        })
        .unwrap_or_else(|| "1".to_string());

    let alloc = index_allocation(store, idx);
    let sh = if shard < alloc.shards.len() { shard } else { 0 };
    let total_copies = alloc.shards[sh].len();
    let mut active_copies = 0usize;
    let mut primary_active = false;
    for c in &alloc.shards[sh] {
        if c.state == "STARTED" {
            active_copies += 1;
            if c.primary {
                primary_active = true;
            }
        }
    }
    let timeout = req
        .param("timeout")
        .filter(|s| !s.is_empty())
        .unwrap_or("1m");
    if !primary_active {
        return Err(ApiError::new(
            "unavailable_shards_exception",
            &format!(
                "[{}][{}] primary shard is not active Timeout: [{}]",
                idx.name, sh, timeout
            ),
            503,
        ));
    }

    let (needed, label) = if spec.eq_ignore_ascii_case("all") {
        (total_copies, "ALL".to_string())
    } else if let Ok(n) = spec.parse::<usize>() {
        (n, spec.clone())
    } else {
        (1, spec.clone())
    };

    if active_copies < needed {
        return Err(ApiError::new(
            "unavailable_shards_exception",
            &format!(
                "[{}][{}] Not enough active copies to meet shard count of [{}] (have {}, needed {}). Timeout: [{}]",
                idx.name, sh, label, active_copies, needed, timeout
            ),
            503,
        ));
    }
    Ok(())
}

pub(crate) fn create_shards_acknowledged(store: &Store, req: &Req, idx: &Index) -> bool {
    let snap = crate::cluster::snapshot();
    if !snap.multi_node {
        return true;
    }
    let alloc = index_allocation(store, idx);
    let spec = req
        .param("wait_for_active_shards")
        .filter(|s| !s.is_empty())
        .map(|s| s.to_string())
        .or_else(|| {
            find_setting_in_map(&idx.settings, "index.write.wait_for_active_shards")
                .map(settings_value_string)
        })
        .unwrap_or_default();

    for copies in &alloc.shards {
        let mut active = 0usize;
        let mut prim_active = false;
        for c in copies {
            if c.state == "STARTED" {
                active += 1;
                if c.primary {
                    prim_active = true;
                }
            }
        }
        if !prim_active {
            return false;
        }
        if spec.eq_ignore_ascii_case("all") && active < copies.len() {
            return false;
        }
        if let Ok(n) = spec.parse::<usize>() {
            if n > active {
                return false;
            }
        }
    }
    true
}

pub(crate) fn handle_reroute(store: &mut Store, req: &Req) -> Response {
    if req.method != "POST" {
        return method_not_allowed(req, &["POST"]);
    }
    let body: Map<String, Value> = if req.body.is_empty() {
        Map::new()
    } else {
        match serde_json::from_slice::<Value>(&req.body) {
            Ok(Value::Object(m)) => m,
            Ok(_) => {
                return err_response(ApiError::new(
                    "parsing_exception",
                    "Expected [START_OBJECT]",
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
        }
    };
    let dry_run = req.bool_param("dry_run");
    let explain = req.bool_param("explain");
    let metric = req.param("metric").unwrap_or("");

    let snap = crate::cluster::snapshot();
    let data_nodes = snap.data_nodes();
    let find_node = |ref_str: &str| -> Option<NodeInfo> {
        data_nodes
            .iter()
            .find(|n| n.name == ref_str || n.id == ref_str)
            .cloned()
    };

    let mut explanations: Vec<Value> = Vec::new();
    let mut relocating: HashMap<String, HashMap<usize, (String, String)>> = HashMap::new();

    if let Some(cmds) = body.get("commands").and_then(|v| v.as_array()) {
        for raw_cmd in cmds {
            let Some(cmd_map) = raw_cmd.as_object() else {
                return err_response(ApiError::new(
                    "parsing_exception",
                    "command must be an object",
                    400,
                ));
            };
            for (cmd_type, raw_params) in cmd_map {
                let Some(params) = raw_params.as_object() else {
                    return err_response(ApiError::new(
                        "parsing_exception",
                        &format!("parameters for [{}] must be an object", cmd_type),
                        400,
                    ));
                };
                let index_name = params
                    .get("index")
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .to_string();
                let shard_id = params
                    .get("shard")
                    .and_then(|v| v.as_i64())
                    .unwrap_or(-1);
                let Some(idx) = store.indices.get(&index_name) else {
                    return err_response(crate::http::shared::err_index_not_found_named(&index_name));
                };
                if shard_id < 0 || shard_id >= idx.num_shards() {
                    return err_response(ApiError::new(
                        "illegal_argument_exception",
                        &format!("invalid shard [{}] for index [{}]", shard_id, index_name),
                        400,
                    ));
                }
                let shard_u = shard_id as usize;
                let alloc = index_allocation(store, idx);

                match cmd_type.as_str() {
                    "move" => {
                        let from_ref = params.get("from_node").and_then(|v| v.as_str()).unwrap_or("");
                        let to_ref = params.get("to_node").and_then(|v| v.as_str()).unwrap_or("");
                        let Some(from_node) = find_node(from_ref) else {
                            return err_response(ApiError::new(
                                "illegal_argument_exception",
                                &format!("failed to resolve [{}], no matching nodes", from_ref),
                                400,
                            ));
                        };
                        let Some(to_node) = find_node(to_ref) else {
                            return err_response(ApiError::new(
                                "illegal_argument_exception",
                                &format!("failed to resolve [{}], no matching nodes", to_ref),
                                400,
                            ));
                        };
                        let mut found_primary: Option<bool> = None;
                        let mut same_shard = false;
                        for c in &alloc.shards[shard_u] {
                            if c.state == "STARTED" && c.node_id == from_node.id {
                                found_primary = Some(c.primary);
                            }
                            if c.state == "STARTED" && c.node_id == to_node.id {
                                same_shard = true;
                            }
                        }
                        let Some(is_primary) = found_primary else {
                            return err_response(ApiError::new(
                                "illegal_argument_exception",
                                &format!(
                                    "[move_allocation] can't move {}, failed to find it on node {{{}}}",
                                    shard_u, from_node.name
                                ),
                                400,
                            ));
                        };
                        if same_shard {
                            return err_response(ApiError::new(
                                "illegal_argument_exception",
                                &format!(
                                    "[move_allocation] can't move [{}][{}], from {{{}}}, to {{{}}}, allocation is not allowed",
                                    index_name, shard_u, from_node.name, to_node.name
                                ),
                                400,
                            ));
                        }
                        if explain {
                            explanations.push(json!({
                                "command": "move",
                                "parameters": {
                                    "index": index_name,
                                    "shard": shard_u,
                                    "from_node": from_ref,
                                    "to_node": to_ref,
                                },
                                "decisions": [
                                    {"decider": "same_shard", "decision": "YES", "explanation": "the shard does not exist on the same node"},
                                    {"decider": "enable", "decision": "YES", "explanation": "all allocations are allowed"},
                                ],
                            }));
                        }
                        if !dry_run {
                            let ov = store
                                .alloc_overrides
                                .entry(index_name.clone())
                                .or_default()
                                .entry(shard_u)
                                .or_default();
                            if is_primary {
                                ov.primary_node = to_node.id.clone();
                            } else {
                                ov.replica_nodes = vec![to_node.id.clone()];
                            }
                            relocating
                                .entry(index_name.clone())
                                .or_default()
                                .insert(shard_u, (from_node.id.clone(), to_node.id.clone()));
                        }
                    }
                    "cancel" => {
                        let node_ref = params.get("node").and_then(|v| v.as_str()).unwrap_or("");
                        let allow_primary = params
                            .get("allow_primary")
                            .and_then(|v| v.as_bool())
                            .unwrap_or(false);
                        let Some(node) = find_node(node_ref) else {
                            return err_response(ApiError::new(
                                "illegal_argument_exception",
                                &format!("failed to resolve [{}], no matching nodes", node_ref),
                                400,
                            ));
                        };
                        let found_primary = alloc.shards[shard_u]
                            .iter()
                            .find(|c| c.state == "STARTED" && c.node_id == node.id)
                            .map(|c| c.primary);
                        let Some(is_primary) = found_primary else {
                            return err_response(ApiError::new(
                                "illegal_argument_exception",
                                &format!(
                                    "[cancel_allocation] can't cancel {} on node {{{}}}, shard not found",
                                    shard_u, node.name
                                ),
                                400,
                            ));
                        };
                        if is_primary && !allow_primary {
                            return err_response(ApiError::new(
                                "illegal_argument_exception",
                                &format!(
                                    "[cancel_allocation] can't cancel {} on node {{{}}}, shard is primary and started",
                                    shard_u, node.name
                                ),
                                400,
                            ));
                        }
                        if !dry_run && !is_primary {
                            let ov = store
                                .alloc_overrides
                                .entry(index_name.clone())
                                .or_default()
                                .entry(shard_u)
                                .or_default();
                            ov.cancelled_replicas += 1;
                            ov.cancel_reason = "REROUTE_CANCELLED".to_string();
                            ov.replica_nodes.clear();
                        }
                    }
                    "allocate_replica" => {
                        let node_ref = params.get("node").and_then(|v| v.as_str()).unwrap_or("");
                        let Some(node) = find_node(node_ref) else {
                            return err_response(ApiError::new(
                                "illegal_argument_exception",
                                &format!("failed to resolve [{}], no matching nodes", node_ref),
                                400,
                            ));
                        };
                        let already_on_node = alloc.shards[shard_u]
                            .iter()
                            .any(|c| c.state == "STARTED" && c.node_id == node.id);
                        let has_unassigned_replica = alloc.shards[shard_u]
                            .iter()
                            .any(|c| !c.primary && c.state == "UNASSIGNED");
                        if already_on_node || !has_unassigned_replica {
                            return err_response(ApiError::new(
                                "illegal_argument_exception",
                                &format!(
                                    "[allocate_replica] allocation of [{}][{}] on node {{{}}} is not allowed",
                                    index_name, shard_u, node.name
                                ),
                                400,
                            ));
                        }
                        if !dry_run {
                            let ov = store
                                .alloc_overrides
                                .entry(index_name.clone())
                                .or_default()
                                .entry(shard_u)
                                .or_default();
                            if ov.cancelled_replicas > 0 {
                                ov.cancelled_replicas -= 1;
                            }
                            ov.replica_nodes.push(node.id.clone());
                        }
                    }
                    _ => {
                        return err_response(ApiError::new(
                            "illegal_argument_exception",
                            &format!("unknown reroute command [{}]", cmd_type),
                            400,
                        ));
                    }
                }
            }
        }
    }

    if !dry_run {
        let all_names: Vec<String> = store.indices.keys().cloned().collect();
        for n in all_names {
            record_alloc(store, &n);
        }
        store.bump_state();
    }

    let mut resp = Map::new();
    resp.insert("acknowledged".to_string(), Value::Bool(true));
    if explain {
        resp.insert("explanations".to_string(), Value::Array(explanations));
    }
    if metric == "none" {
        resp.insert(
            "state".to_string(),
            json!({"cluster_uuid": snap.cluster_uuid}),
        );
    } else {
        let mut names: Vec<String> = store.indices.keys().cloned().collect();
        names.sort();
        let mut rt_indices = Map::new();
        for name in names {
            let idx = &store.indices[&name];
            let mut shards_map = Map::new();
            if !idx.closed {
                let alloc = index_allocation(store, idx);
                for (i, copies) in alloc.shards.iter().enumerate() {
                    let mut arr = Vec::with_capacity(copies.len());
                    for c in copies {
                        let mut state = c.state.clone();
                        let mut node_val = if c.node_id.is_empty() {
                            Value::Null
                        } else {
                            Value::String(c.node_id.clone())
                        };
                        let mut reloc_node = Value::Null;
                        if let Some(m) = relocating.get(&name) {
                            if let Some((from_id, to_id)) = m.get(&i) {
                                if c.node_id == *to_id {
                                    state = "RELOCATING".to_string();
                                    node_val = Value::String(from_id.clone());
                                    reloc_node = Value::String(to_id.clone());
                                }
                            }
                        }
                        arr.push(json!({
                            "index": name,
                            "shard": i,
                            "primary": c.primary,
                            "state": state,
                            "node": node_val,
                            "relocating_node": reloc_node,
                        }));
                    }
                    shards_map.insert(i.to_string(), Value::Array(arr));
                }
            }
            rt_indices.insert(name, json!({"shards": shards_map}));
        }
        resp.insert(
            "state".to_string(),
            json!({
                "cluster_name": snap.cluster_name,
                "cluster_uuid": snap.cluster_uuid,
                "version": store.state_version,
                "routing_table": {"indices": rt_indices},
            }),
        );
    }
    json_response(200, Value::Object(resp))
}
