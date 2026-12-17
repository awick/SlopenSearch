//! Shard allocation, filtering, auto_expand_replicas, explain deciders,
//! and search preference copy selection for multi-node clusters.

use std::collections::{BTreeMap, HashMap, HashSet};

use serde_json::{json, Map, Value};

use super::{NodeInfo, Snapshot};

#[derive(Clone, Debug)]
pub struct ShardCopy {
    pub index: String,
    pub shard: usize,
    pub primary: bool,
    pub state: String, // "STARTED", "UNASSIGNED", "RELOCATING"
    pub node_id: String,
    pub node_name: String,
    pub relocating_node_id: String,
    pub unassigned_reason: String,
    pub unassigned_details: String,
}

#[derive(Clone, Debug, Default)]
pub struct AllocationOverride {
    pub primary_node: String,
    pub replica_nodes: Vec<String>,
    pub cancelled_replicas: usize,
    pub cancel_reason: String,
    pub left_node_id: String,
}

#[derive(Clone, Debug)]
pub struct IndexAllocation {
    pub index: String,
    pub num_shards: usize,
    pub num_replicas: usize,
    pub shards: Vec<Vec<ShardCopy>>,
}

#[derive(Clone, Debug, Default)]
pub struct AllocationSettings {
    pub require: HashMap<String, Vec<String>>,
    pub include: HashMap<String, Vec<String>>,
    pub exclude: HashMap<String, Vec<String>>,
    pub total_shards_per_node: i64,
    pub cluster_enable: String,
    pub overrides: HashMap<usize, AllocationOverride>,
    pub added_replica: bool,
    pub awareness_attr: String,
    pub forced_zones: Vec<String>,
    pub awareness_balance: bool,
}

/// Computes the effective replica count from an `index.auto_expand_replicas` spec
/// like `"0-all"`, `"0-1"`, `"1-2"`, `"0-5"`.
pub fn expand_replicas(spec: &str, data_node_count: usize) -> Option<usize> {
    let spec = spec.trim().to_ascii_lowercase();
    if spec.is_empty() || spec == "false" {
        return None;
    }
    let (lo_str, hi_str) = spec.split_once('-')?;
    let lo: usize = lo_str.trim().parse().ok()?;
    let max_cap = data_node_count.saturating_sub(1);
    let hi_str = hi_str.trim();
    if hi_str == "all" {
        return Some(max_cap.max(lo));
    }
    let hi: usize = hi_str.parse().ok()?;
    Some(max_cap.min(hi).max(lo))
}

fn split_csv(s: &str) -> Vec<String> {
    s.split(',')
        .map(|p| p.trim().to_string())
        .filter(|p| !p.is_empty())
        .collect()
}

pub fn parse_allocation_filter(
    flat_settings: &HashMap<String, String>,
    cluster_enable: &str,
) -> AllocationSettings {
    let mut cfg = AllocationSettings {
        total_shards_per_node: -1,
        cluster_enable: if cluster_enable.is_empty() {
            "all".to_string()
        } else {
            cluster_enable.to_string()
        },
        ..Default::default()
    };
    for (k, v) in flat_settings {
        let rest = k.strip_prefix("index.").unwrap_or(k);
        if rest == "routing.allocation.total_shards_per_node" {
            if let Ok(n) = v.trim().parse::<i64>() {
                cfg.total_shards_per_node = n;
            }
            continue;
        }
        if let Some(attr) = rest.strip_prefix("routing.allocation.require.") {
            let vals = split_csv(v);
            if !vals.is_empty() {
                cfg.require.insert(attr.to_string(), vals);
            }
        } else if let Some(attr) = rest.strip_prefix("routing.allocation.include.") {
            let vals = split_csv(v);
            if !vals.is_empty() {
                cfg.include.insert(attr.to_string(), vals);
            }
        } else if let Some(attr) = rest.strip_prefix("routing.allocation.exclude.") {
            let vals = split_csv(v);
            if !vals.is_empty() {
                cfg.exclude.insert(attr.to_string(), vals);
            }
        }
    }
    cfg
}

pub fn node_matches_attr(n: &NodeInfo, key: &str, vals: &[String]) -> bool {
    let target = match key {
        "_name" => n.name.as_str(),
        "_id" => n.id.as_str(),
        "_ip" | "_host" => "127.0.0.1",
        _ => n.attrs.get(key).map(|s| s.as_str()).unwrap_or(""),
    };
    for pattern in vals {
        if crate::resp::glob_match(pattern, target) {
            return true;
        }
    }
    false
}

pub fn node_passes_filters(n: &NodeInfo, cfg: &AllocationSettings) -> Result<(), String> {
    for (k, vals) in &cfg.require {
        if !node_matches_attr(n, k, vals) {
            return Err(format!(
                "does not match index setting [index.routing.allocation.require] filters [{}:\"{}\"]",
                k,
                vals.join(",")
            ));
        }
    }
    if !cfg.include.is_empty() {
        let mut any = false;
        let mut parts = Vec::new();
        for (k, vals) in &cfg.include {
            parts.push(format!("{}:\"{}\"", k, vals.join(",")));
            if node_matches_attr(n, k, vals) {
                any = true;
            }
        }
        if !any {
            parts.sort();
            return Err(format!(
                "does not match index setting [index.routing.allocation.include] filters [{}]",
                parts.join(",")
            ));
        }
    }
    for (k, vals) in &cfg.exclude {
        if node_matches_attr(n, k, vals) {
            return Err(format!(
                "matches index setting [index.routing.allocation.exclude] filters [{}:\"{}\"]",
                k,
                vals.join(",")
            ));
        }
    }
    Ok(())
}

pub fn allocate_index(
    snap: &Snapshot,
    index_name: &str,
    num_shards: usize,
    num_replicas: usize,
    cfg: &AllocationSettings,
) -> IndexAllocation {
    let mut alloc = IndexAllocation {
        index: index_name.to_string(),
        num_shards,
        num_replicas,
        shards: vec![Vec::new(); num_shards],
    };
    if !snap.multi_node {
        for s in 0..num_shards {
            let mut copies = Vec::with_capacity(1 + num_replicas);
            copies.push(ShardCopy {
                index: index_name.to_string(),
                shard: s,
                primary: true,
                state: "STARTED".to_string(),
                node_id: snap.local.id.clone(),
                node_name: snap.local.name.clone(),
                relocating_node_id: String::new(),
                unassigned_reason: String::new(),
                unassigned_details: String::new(),
            });
            for _ in 0..num_replicas {
                copies.push(ShardCopy {
                    index: index_name.to_string(),
                    shard: s,
                    primary: false,
                    state: "UNASSIGNED".to_string(),
                    node_id: String::new(),
                    node_name: String::new(),
                    relocating_node_id: String::new(),
                    unassigned_reason: "INDEX_CREATED".to_string(),
                    unassigned_details: String::new(),
                });
            }
            alloc.shards[s] = copies;
        }
        return alloc;
    }

    let data_nodes = snap.data_nodes();
    let eligible: Vec<NodeInfo> = data_nodes
        .iter()
        .filter(|n| node_passes_filters(n, cfg).is_ok())
        .cloned()
        .collect();
    let eligible_by_id: HashMap<&str, &NodeInfo> =
        eligible.iter().map(|n| (n.id.as_str(), n)).collect();

    let enable = {
        let s = cfg.cluster_enable.trim().to_ascii_lowercase();
        if s.is_empty() {
            "all".to_string()
        } else {
            s
        }
    };
    let allow_primaries = enable != "none";
    let allow_replicas = enable == "all";
    let limit = cfg.total_shards_per_node;

    let mut per_node_count: HashMap<String, i64> = HashMap::new();
    let mut used_per_shard: Vec<HashSet<String>> = vec![HashSet::new(); num_shards];
    let mut primaries: Vec<ShardCopy> = Vec::with_capacity(num_shards);

    let aw_attr = cfg.awareness_attr.trim();
    let max_per_zone: usize = if !aw_attr.is_empty() {
        let mut zset: HashSet<&str> = HashSet::new();
        for n in &data_nodes {
            if let Some(z) = n.attrs.get(aw_attr) {
                if !z.is_empty() {
                    zset.insert(z.as_str());
                }
            }
        }
        for z in &cfg.forced_zones {
            if !z.is_empty() {
                zset.insert(z.as_str());
            }
        }
        if !zset.is_empty() {
            let total_copies = 1 + num_replicas;
            (total_copies + zset.len() - 1) / zset.len()
        } else {
            0
        }
    } else {
        0
    };
    let mut zone_counts_per_shard: Vec<HashMap<String, usize>> = vec![HashMap::new(); num_shards];

    let can_take = |node_id: &str,
                    used: &HashSet<String>,
                    counts: &HashMap<String, i64>|
     -> bool {
        if used.contains(node_id) {
            return false;
        }
        if limit > 0 && counts.get(node_id).copied().unwrap_or(0) >= limit {
            return false;
        }
        true
    };

    // Pass 1: allocate primaries.
    for s in 0..num_shards {
        let forced = cfg
            .overrides
            .get(&s)
            .map(|o| o.primary_node.as_str())
            .unwrap_or("");
        let mut chosen: Option<&NodeInfo> = None;
        if !forced.is_empty() {
            if let Some(&n) = eligible_by_id.get(forced) {
                if can_take(&n.id, &used_per_shard[s], &per_node_count) {
                    chosen = Some(n);
                }
            }
        }
        if chosen.is_none() && allow_primaries && !eligible.is_empty() {
            for k in 0..eligible.len() {
                let cand = &eligible[(s + k) % eligible.len()];
                if can_take(&cand.id, &used_per_shard[s], &per_node_count) {
                    chosen = Some(cand);
                    break;
                }
            }
        }
        if let Some(n) = chosen {
            *per_node_count.entry(n.id.clone()).or_insert(0) += 1;
            used_per_shard[s].insert(n.id.clone());
            if !aw_attr.is_empty() {
                if let Some(z) = n.attrs.get(aw_attr) {
                    if !z.is_empty() {
                        *zone_counts_per_shard[s].entry(z.clone()).or_insert(0) += 1;
                    }
                }
            }
            primaries.push(ShardCopy {
                index: index_name.to_string(),
                shard: s,
                primary: true,
                state: "STARTED".to_string(),
                node_id: n.id.clone(),
                node_name: n.name.clone(),
                relocating_node_id: String::new(),
                unassigned_reason: String::new(),
                unassigned_details: String::new(),
            });
        } else {
            let (reason, details) = match cfg.overrides.get(&s) {
                Some(ov) if !ov.left_node_id.is_empty() => (
                    "NODE_LEFT".to_string(),
                    format!("node_left [{}]", ov.left_node_id),
                ),
                _ => ("INDEX_CREATED".to_string(), String::new()),
            };
            primaries.push(ShardCopy {
                index: index_name.to_string(),
                shard: s,
                primary: true,
                state: "UNASSIGNED".to_string(),
                node_id: String::new(),
                node_name: String::new(),
                relocating_node_id: String::new(),
                unassigned_reason: reason,
                unassigned_details: details,
            });
        }
    }

    // Pass 2: allocate replicas.
    for s in 0..num_shards {
        let mut copies = Vec::with_capacity(1 + num_replicas);
        let prim_started = primaries[s].state == "STARTED";
        copies.push(primaries[s].clone());
        let ov = cfg.overrides.get(&s);
        let cancelled = ov.map(|o| o.cancelled_replicas).unwrap_or(0);
        let default_reason = if cfg.added_replica {
            "REPLICA_ADDED"
        } else {
            "INDEX_CREATED"
        };
        let forced_replicas: &[String] = ov.map(|o| o.replica_nodes.as_slice()).unwrap_or(&[]);

        for r in 0..num_replicas {
            if !prim_started {
                copies.push(ShardCopy {
                    index: index_name.to_string(),
                    shard: s,
                    primary: false,
                    state: "UNASSIGNED".to_string(),
                    node_id: String::new(),
                    node_name: String::new(),
                    relocating_node_id: String::new(),
                    unassigned_reason: default_reason.to_string(),
                    unassigned_details: String::new(),
                });
                continue;
            }
            if r < forced_replicas.len() && !forced_replicas[r].is_empty() {
                if let Some(&n) = eligible_by_id.get(forced_replicas[r].as_str()) {
                    if can_take(&n.id, &used_per_shard[s], &per_node_count) {
                        *per_node_count.entry(n.id.clone()).or_insert(0) += 1;
                        used_per_shard[s].insert(n.id.clone());
                        if !aw_attr.is_empty() {
                            if let Some(z) = n.attrs.get(aw_attr) {
                                if !z.is_empty() {
                                    *zone_counts_per_shard[s].entry(z.clone()).or_insert(0) += 1;
                                }
                            }
                        }
                        copies.push(ShardCopy {
                            index: index_name.to_string(),
                            shard: s,
                            primary: false,
                            state: "STARTED".to_string(),
                            node_id: n.id.clone(),
                            node_name: n.name.clone(),
                            relocating_node_id: String::new(),
                            unassigned_reason: String::new(),
                            unassigned_details: String::new(),
                        });
                        continue;
                    }
                }
            }
            if !allow_replicas || r >= num_replicas.saturating_sub(cancelled) {
                let reason = if r >= num_replicas.saturating_sub(cancelled)
                    && ov.map(|o| !o.cancel_reason.is_empty()).unwrap_or(false)
                {
                    ov.unwrap().cancel_reason.clone()
                } else {
                    default_reason.to_string()
                };
                copies.push(ShardCopy {
                    index: index_name.to_string(),
                    shard: s,
                    primary: false,
                    state: "UNASSIGNED".to_string(),
                    node_id: String::new(),
                    node_name: String::new(),
                    relocating_node_id: String::new(),
                    unassigned_reason: reason,
                    unassigned_details: String::new(),
                });
                continue;
            }
            let mut chosen: Option<&NodeInfo> = None;
            if !aw_attr.is_empty() && max_per_zone > 0 {
                let mut best_zone_cnt = max_per_zone;
                for k in 0..eligible.len() {
                    let cand = &eligible[(s + r + 1 + k) % eligible.len()];
                    if !can_take(&cand.id, &used_per_shard[s], &per_node_count) {
                        continue;
                    }
                    let z = cand.attrs.get(aw_attr).map(|s| s.as_str()).unwrap_or("");
                    let zc = zone_counts_per_shard[s].get(z).copied().unwrap_or(0);
                    if !cfg.forced_zones.is_empty() && zc >= max_per_zone {
                        continue;
                    }
                    if zc < best_zone_cnt || (chosen.is_none() && cfg.forced_zones.is_empty()) {
                        chosen = Some(cand);
                        best_zone_cnt = zc;
                        if zc == 0 {
                            break;
                        }
                    }
                }
            } else {
                for k in 0..eligible.len() {
                    let cand = &eligible[(s + r + 1 + k) % eligible.len()];
                    if can_take(&cand.id, &used_per_shard[s], &per_node_count) {
                        chosen = Some(cand);
                        break;
                    }
                }
            }
            if let Some(n) = chosen {
                *per_node_count.entry(n.id.clone()).or_insert(0) += 1;
                used_per_shard[s].insert(n.id.clone());
                if !aw_attr.is_empty() {
                    if let Some(z) = n.attrs.get(aw_attr) {
                        if !z.is_empty() {
                            *zone_counts_per_shard[s].entry(z.clone()).or_insert(0) += 1;
                        }
                    }
                }
                copies.push(ShardCopy {
                    index: index_name.to_string(),
                    shard: s,
                    primary: false,
                    state: "STARTED".to_string(),
                    node_id: n.id.clone(),
                    node_name: n.name.clone(),
                    relocating_node_id: String::new(),
                    unassigned_reason: String::new(),
                    unassigned_details: String::new(),
                });
            } else {
                let (reason, details) = match ov {
                    Some(o) if !o.left_node_id.is_empty() => (
                        "NODE_LEFT".to_string(),
                        format!("node_left [{}]", o.left_node_id),
                    ),
                    _ => (default_reason.to_string(), String::new()),
                };
                copies.push(ShardCopy {
                    index: index_name.to_string(),
                    shard: s,
                    primary: false,
                    state: "UNASSIGNED".to_string(),
                    node_id: String::new(),
                    node_name: String::new(),
                    relocating_node_id: String::new(),
                    unassigned_reason: reason,
                    unassigned_details: details,
                });
            }
        }
        alloc.shards[s] = copies;
    }

    alloc
}

pub fn explain_unassigned(
    snap: &Snapshot,
    alloc: &IndexAllocation,
    shard: usize,
    primary: bool,
    cfg: &AllocationSettings,
) -> Value {
    let data_nodes = snap.data_nodes();
    let copies = &alloc.shards[shard];
    let target = copies
        .iter()
        .find(|c| c.primary == primary && c.state == "UNASSIGNED")
        .or_else(|| copies.iter().find(|c| c.primary == primary));

    if target.is_none() || target.unwrap().state == "STARTED" {
        let (node_id, node_name) = target
            .map(|c| (c.node_id.clone(), c.node_name.clone()))
            .unwrap_or_default();
        return json!({
            "index": alloc.index,
            "shard": shard,
            "primary": primary,
            "current_state": "started",
            "current_node": {"id": node_id, "name": node_name},
            "can_remain_on_current_node": "yes",
        });
    }
    let target = target.unwrap();

    let enable = {
        let s = cfg.cluster_enable.trim().to_ascii_lowercase();
        if s.is_empty() {
            "all".to_string()
        } else {
            s
        }
    };

    let mut per_node: HashMap<&str, i64> = HashMap::new();
    let mut has_this_shard: HashSet<&str> = HashSet::new();
    let mut zone_counts: HashMap<&str, usize> = HashMap::new();
    let aw_attr = cfg.awareness_attr.trim();
    let total_copies = 1 + alloc.num_replicas;
    let mut total_zones = 0usize;
    let mut max_per_zone = 0usize;
    if !aw_attr.is_empty() {
        let mut zset: HashSet<&str> = HashSet::new();
        for dn in &data_nodes {
            if let Some(z) = dn.attrs.get(aw_attr) {
                if !z.is_empty() {
                    zset.insert(z.as_str());
                }
            }
        }
        for z in &cfg.forced_zones {
            if !z.is_empty() {
                zset.insert(z.as_str());
            }
        }
        total_zones = zset.len();
        if total_zones > 0 {
            max_per_zone = (total_copies + total_zones - 1) / total_zones;
        }
    }
    let node_by_id: HashMap<&str, &NodeInfo> =
        data_nodes.iter().map(|n| (n.id.as_str(), n)).collect();
    for (s_idx, sh) in alloc.shards.iter().enumerate() {
        for c in sh {
            if c.state == "STARTED" && !c.node_id.is_empty() {
                *per_node.entry(c.node_id.as_str()).or_insert(0) += 1;
                if s_idx == shard {
                    has_this_shard.insert(c.node_id.as_str());
                    if !aw_attr.is_empty() {
                        if let Some(&dn) = node_by_id.get(c.node_id.as_str()) {
                            if let Some(z) = dn.attrs.get(aw_attr) {
                                if !z.is_empty() {
                                    *zone_counts.entry(z.as_str()).or_insert(0) += 1;
                                }
                            }
                        }
                    }
                }
            }
        }
    }

    let mut decisions = Vec::with_capacity(data_nodes.len());
    let mut can_allocate_any = false;
    for n in &data_nodes {
        let mut decs = Vec::new();
        let mut no = false;
        if enable == "none" || (!primary && enable != "all") {
            no = true;
            decs.push(json!({
                "decider": "enable",
                "decision": "NO",
                "explanation": format!("no allocations are allowed due to cluster setting [cluster.routing.allocation.enable={}]", enable),
            }));
        } else {
            if let Err(reason) = node_passes_filters(n, cfg) {
                no = true;
                decs.push(json!({
                    "decider": "filter",
                    "decision": "NO",
                    "explanation": format!("node {}", reason),
                }));
            }
            if has_this_shard.contains(n.id.as_str()) {
                no = true;
                decs.push(json!({
                    "decider": "same_shard",
                    "decision": "NO",
                    "explanation": format!("a copy of this shard is already allocated to this node [[{}][{}], node[{}], s[STARTED]]", alloc.index, shard, n.id),
                }));
            }
            if cfg.total_shards_per_node > 0
                && per_node.get(n.id.as_str()).copied().unwrap_or(0) >= cfg.total_shards_per_node
            {
                no = true;
                decs.push(json!({
                    "decider": "shards_limit",
                    "decision": "NO",
                    "explanation": format!("too many shards [{}] allocated to this node for index [{}], index setting [index.routing.allocation.total_shards_per_node={}]",
                        per_node.get(n.id.as_str()).copied().unwrap_or(0), alloc.index, cfg.total_shards_per_node),
                }));
            }
            if !aw_attr.is_empty() && !cfg.forced_zones.is_empty() && max_per_zone > 0 {
                if let Some(nz) = n.attrs.get(aw_attr) {
                    let zc = zone_counts.get(nz.as_str()).copied().unwrap_or(0);
                    if !nz.is_empty() && zc >= max_per_zone {
                        no = true;
                        decs.push(json!({
                            "decider": "awareness",
                            "decision": "NO",
                            "explanation": format!(
                                "there are too many copies of the shard allocated to nodes with attribute [{}], there are [{}] total configured shard copies for this shard id and [{}] total attribute values, matched set of [{}] already allocated copies for attribute value [{}]",
                                aw_attr, total_copies, total_zones, zc, nz
                            ),
                        }));
                    }
                }
            }
        }
        let node_dec = if no {
            "no"
        } else {
            can_allocate_any = true;
            "yes"
        };
        let attrs: Map<String, Value> = n
            .attrs
            .iter()
            .map(|(k, v)| (k.clone(), Value::String(v.clone())))
            .collect();
        decisions.push(json!({
            "node_id": n.id,
            "node_name": n.name,
            "transport_address": n.transport_addr,
            "node_attributes": Value::Object(attrs),
            "node_decision": node_dec,
            "deciders": decs,
        }));
    }

    let can_alloc = if can_allocate_any { "yes" } else { "no" };
    let reason = if target.unassigned_reason.is_empty() {
        "INDEX_CREATED"
    } else {
        target.unassigned_reason.as_str()
    };

    let mut unassigned_info = Map::new();
    unassigned_info.insert("reason".into(), json!(reason));
    unassigned_info.insert("last_allocation_status".into(), json!("no_attempt"));
    if !target.unassigned_details.is_empty() {
        unassigned_info.insert("details".into(), json!(target.unassigned_details));
    }

    json!({
        "index": alloc.index,
        "shard": shard,
        "primary": primary,
        "current_state": "unassigned",
        "unassigned_info": Value::Object(unassigned_info),
        "can_allocate": can_alloc,
        "allocate_explanation": if can_allocate_any {
            "can allocate the shard"
        } else {
            "cannot allocate because allocation is not permitted to any of the nodes"
        },
        "node_allocation_decisions": decisions,
    })
}

fn fnv1a64(s: &str) -> u64 {
    let mut h: u64 = 14695981039346656037;
    for b in s.as_bytes() {
        h ^= *b as u64;
        h = h.wrapping_mul(1099511628211);
    }
    h
}

pub fn select_shard_copies(
    snap: &Snapshot,
    copies: &[ShardCopy],
    preference: &str,
) -> Result<Vec<ShardCopy>, String> {
    let mut started: Vec<ShardCopy> = copies
        .iter()
        .filter(|c| c.state == "STARTED" && !c.node_id.is_empty())
        .cloned()
        .collect();
    if started.is_empty() {
        return Ok(Vec::new());
    }
    started.sort_by(|a, b| a.node_id.cmp(&b.node_id));

    let pref = preference.trim();
    if pref.is_empty() || pref.starts_with("_shards:") {
        return Ok(started);
    }
    // Strip leading `_shards:...|` if chained.
    let pref = if pref.starts_with("_shards:") {
        if let Some((_, rest)) = pref.split_once('|') {
            rest.trim()
        } else {
            return Ok(started);
        }
    } else {
        pref
    };

    if pref == "_primary" || pref == "_primary_first" {
        let mut prim: Vec<ShardCopy> = started.iter().filter(|c| c.primary).cloned().collect();
        if pref == "_primary" {
            return Ok(prim);
        }
        let mut rest: Vec<ShardCopy> = started.into_iter().filter(|c| !c.primary).collect();
        prim.append(&mut rest);
        return Ok(prim);
    }
    if pref == "_replica" || pref == "_replica_first" {
        let mut rep: Vec<ShardCopy> = started.iter().filter(|c| !c.primary).cloned().collect();
        if pref == "_replica" {
            return Ok(rep);
        }
        let mut rest: Vec<ShardCopy> = started.into_iter().filter(|c| c.primary).collect();
        rep.append(&mut rest);
        return Ok(rep);
    }
    if pref == "_local" {
        let mut local: Vec<ShardCopy> = Vec::new();
        let mut other: Vec<ShardCopy> = Vec::new();
        for c in started {
            if c.node_id == snap.local.id {
                local.push(c);
            } else {
                other.push(c);
            }
        }
        local.append(&mut other);
        return Ok(local);
    }
    if pref == "_only_local" {
        return Ok(started
            .into_iter()
            .filter(|c| c.node_id == snap.local.id)
            .collect());
    }
    if let Some(spec) = pref.strip_prefix("_only_nodes:") {
        let matched = filter_copies_by_node_spec(snap, &started, spec);
        if matched.is_empty() {
            let first = &started[0];
            return Err(format!(
                "no data nodes with criteria [{}] found for shard: [{}][{}]",
                spec, first.index, first.shard
            ));
        }
        return Ok(matched);
    }
    if let Some(spec) = pref.strip_prefix("_prefer_nodes:") {
        let wanted: HashSet<&str> = spec
            .split(',')
            .map(|s| s.trim())
            .filter(|s| !s.is_empty())
            .collect();
        let mut preferred = Vec::new();
        let mut others = Vec::new();
        for c in started {
            if wanted.contains(c.node_id.as_str()) {
                preferred.push(c);
            } else {
                others.push(c);
            }
        }
        preferred.append(&mut others);
        return Ok(preferred);
    }

    // Custom preference string: deterministic rotation across all coordinators.
    let key = format!("{}|{}|{}", pref, started[0].index, started[0].shard);
    let idx = (fnv1a64(&key) as usize) % started.len();
    let mut rotated = Vec::with_capacity(started.len());
    rotated.extend_from_slice(&started[idx..]);
    rotated.extend_from_slice(&started[..idx]);
    Ok(rotated)
}

fn filter_copies_by_node_spec(
    snap: &Snapshot,
    copies: &[ShardCopy],
    spec: &str,
) -> Vec<ShardCopy> {
    let by_id: HashMap<&str, &NodeInfo> = snap.nodes.iter().map(|n| (n.id.as_str(), n)).collect();
    let mut attrs: BTreeMap<String, Vec<String>> = BTreeMap::new();
    let mut tokens: Vec<String> = Vec::new();
    for part in spec.split(',') {
        let part = part.trim();
        if part.is_empty() {
            continue;
        }
        if let Some((k, v)) = part.split_once(':') {
            attrs
                .entry(k.trim().to_string())
                .or_default()
                .push(v.trim().to_string());
        } else {
            tokens.push(part.to_string());
        }
    }
    copies
        .iter()
        .filter(|c| {
            let Some(&n) = by_id.get(c.node_id.as_str()) else {
                return false;
            };
            let mut ok = false;
            if !tokens.is_empty() {
                for tok in &tokens {
                    if crate::resp::glob_match(tok, &n.id) || crate::resp::glob_match(tok, &n.name)
                    {
                        ok = true;
                        break;
                    }
                }
            }
            if !attrs.is_empty() {
                let mut attr_ok = true;
                for (k, vals) in &attrs {
                    if !node_matches_attr(n, k, vals) {
                        attr_ok = false;
                        break;
                    }
                }
                if attr_ok {
                    ok = true;
                }
            }
            ok
        })
        .cloned()
        .collect()
}
