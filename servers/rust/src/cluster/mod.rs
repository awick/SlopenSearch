//! Multi-node identity, peer discovery over a separate authenticated transport
//! port, Raft-style term/vote cluster-manager election, quorum tracking, and
//! live node membership.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::io::{Read, Write};
use std::net::{SocketAddr, TcpStream};
use std::path::PathBuf;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

use axum::extract::State;
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post};
use axum::{Json, Router};
use base64::Engine;
use ring::rand::{SecureRandom, SystemRandom};
use serde::{Deserialize, Serialize};

use crate::model::{CLUSTER_NAME, CLUSTER_UUID, NODE_ID, NODE_NAME};
use crate::resp::glob_match;

pub mod allocation;

static CLUSTER: OnceLock<Arc<ClusterManager>> = OnceLock::new();

pub fn global() -> Option<Arc<ClusterManager>> {
    CLUSTER.get().cloned()
}

#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct NodeInfo {
    pub id: String,
    pub name: String,
    pub roles: Vec<String>,
    pub attrs: BTreeMap<String, String>,
    pub http_addr: String,
    pub transport_addr: String,
    pub cluster_name: String,
}

impl NodeInfo {
    pub fn has_role(&self, role: &str) -> bool {
        let target = if role == "master" { "cluster_manager" } else { role };
        self.roles.iter().any(|r| r == target)
    }

    pub fn role_letters(&self) -> String {
        let mut s = String::new();
        if self.has_role("data") {
            s.push('d');
        }
        if self.has_role("ingest") {
            s.push('i');
        }
        if self.has_role("cluster_manager") {
            s.push('m');
        }
        if self.has_role("remote_cluster_client") {
            s.push('r');
        }
        if s.is_empty() {
            "-".to_string()
        } else {
            s
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub struct VotingExclusion {
    pub node_id: String,
    pub node_name: String,
}

#[derive(Clone, Debug)]
pub struct Snapshot {
    pub multi_node: bool,
    pub cluster_name: String,
    pub cluster_uuid: String,
    pub term: i64,
    pub manager_id: String,
    pub has_quorum: bool,
    pub local: NodeInfo,
    pub nodes: Vec<NodeInfo>,
    pub last_committed_config: Vec<String>,
    pub last_accepted_config: Vec<String>,
    pub voting_config_exclusions: Vec<VotingExclusion>,
}

impl Snapshot {
    pub fn data_node_count(&self) -> usize {
        self.nodes.iter().filter(|n| n.has_role("data")).count()
    }

    pub fn data_nodes(&self) -> Vec<NodeInfo> {
        self.nodes.iter().filter(|n| n.has_role("data")).cloned().collect()
    }

    pub fn node_by_id(&self, id: &str) -> Option<&NodeInfo> {
        self.nodes.iter().find(|n| n.id == id)
    }
}

pub fn select_nodes(nodes: &[NodeInfo], local_id: &str, manager_id: &str, selector: &str) -> Vec<NodeInfo> {
    if selector.is_empty() {
        return nodes.to_vec();
    }
    let mut selected: HashSet<&str> = HashSet::new();
    let by_id: HashMap<&str, &NodeInfo> = nodes.iter().map(|n| (n.id.as_str(), n)).collect();
    for raw in selector.split(',') {
        let tok = raw.trim();
        if tok.is_empty() {
            continue;
        }
        match tok {
            "_all" | "*" => {
                for n in nodes {
                    selected.insert(n.id.as_str());
                }
                continue;
            }
            "_local" => {
                if by_id.contains_key(local_id) {
                    selected.insert(local_id);
                }
                continue;
            }
            "_cluster_manager" | "_master" => {
                if !manager_id.is_empty() && by_id.contains_key(manager_id) {
                    selected.insert(manager_id);
                }
                continue;
            }
            _ => {}
        }
        if let Some((k, v)) = tok.split_once(':') {
            if !k.is_empty() {
                if v == "true" || v == "false" {
                    let want = v == "true";
                    if matches!(k, "cluster_manager" | "master" | "data" | "ingest" | "remote_cluster_client") {
                        for n in nodes {
                            if n.has_role(k) {
                                if want {
                                    selected.insert(n.id.as_str());
                                } else {
                                    selected.remove(n.id.as_str());
                                }
                            }
                        }
                        continue;
                    }
                }
                for n in nodes {
                    if n.attrs.get(k).map(String::as_str) == Some(v) {
                        selected.insert(n.id.as_str());
                    }
                }
                continue;
            }
        }
        if tok.starts_with('_') {
            continue;
        }
        let wild = tok.contains('*') || tok.contains('?');
        for n in nodes {
            if n.id == tok || n.name == tok || (wild && (glob_match(tok, &n.id) || glob_match(tok, &n.name))) {
                selected.insert(n.id.as_str());
            }
        }
    }
    nodes
        .iter()
        .filter(|n| selected.contains(n.id.as_str()))
        .cloned()
        .collect()
}

#[derive(Clone)]
pub struct Config {
    pub data_dir: Option<PathBuf>,
    pub cluster_name: String,
    pub node_name: String,
    pub roles: Vec<String>,
    pub attrs: BTreeMap<String, String>,
    pub http_addr: String,
    pub transport_addr: String,
    pub transport_token: String,
    pub seed_hosts: Vec<String>,
    pub initial_manager_nodes: Vec<String>,
}

impl Config {
    pub fn from_env(http_addr: &str) -> Self {
        let in_memory = std::env::var("SLOP_IN_MEMORY")
            .ok()
            .map(|v| matches!(v.trim().to_ascii_lowercase().as_str(), "1" | "true" | "yes"))
            .unwrap_or(false);
        let data_dir = if in_memory {
            None
        } else {
            let dir = std::env::var("SLOP_DATA_DIR").unwrap_or_else(|_| "data".to_string());
            if dir.trim().is_empty() {
                None
            } else {
                Some(PathBuf::from(dir))
            }
        };
        let cluster_name = std::env::var("SLOP_CLUSTER_NAME")
            .ok()
            .filter(|s| !s.trim().is_empty())
            .unwrap_or_else(|| CLUSTER_NAME.to_string());
        let node_name = std::env::var("SLOP_NODE_NAME")
            .ok()
            .filter(|s| !s.trim().is_empty())
            .unwrap_or_else(|| NODE_NAME.to_string());
        let roles = match std::env::var("SLOP_NODE_ROLES") {
            Ok(raw) if !raw.trim().is_empty() => raw
                .split(',')
                .map(|s| s.trim().to_string())
                .filter(|s| !s.is_empty())
                .collect(),
            _ => vec![
                "cluster_manager".to_string(),
                "data".to_string(),
                "ingest".to_string(),
                "remote_cluster_client".to_string(),
            ],
        };
        let mut attrs = BTreeMap::new();
        if let Ok(raw) = std::env::var("SLOP_NODE_ATTRS") {
            for pair in raw.split(',') {
                if let Some((k, v)) = pair.trim().split_once('=') {
                    let k = k.trim();
                    if !k.is_empty() {
                        attrs.insert(k.to_string(), v.trim().to_string());
                    }
                }
            }
        }
        let transport_port = std::env::var("SLOP_TRANSPORT_PORT").unwrap_or_default();
        let transport_host = std::env::var("SLOP_TRANSPORT_HOST")
            .ok()
            .filter(|s| !s.trim().is_empty())
            .unwrap_or_else(|| "127.0.0.1".to_string());
        let transport_addr = if transport_port.trim().is_empty() {
            String::new()
        } else {
            format!("{}:{}", transport_host.trim(), transport_port.trim())
        };
        let seed_hosts = std::env::var("SLOP_SEED_HOSTS")
            .unwrap_or_default()
            .split(',')
            .map(|s| s.trim().to_string())
            .filter(|s| !s.is_empty())
            .collect();
        let initial_manager_nodes = std::env::var("SLOP_INITIAL_CLUSTER_MANAGER_NODES")
            .unwrap_or_default()
            .split(',')
            .map(|s| s.trim().to_string())
            .filter(|s| !s.is_empty())
            .collect();
        Self {
            data_dir,
            cluster_name,
            node_name,
            roles,
            attrs,
            http_addr: http_addr.to_string(),
            transport_addr,
            transport_token: std::env::var("SLOP_TRANSPORT_TOKEN").unwrap_or_default(),
            seed_hosts,
            initial_manager_nodes,
        }
    }
}

#[derive(Default, Serialize, Deserialize)]
struct PersistedMeta {
    node_id: String,
    cluster_uuid: String,
    term: i64,
    voted_for: String,
    last_committed_config: Vec<String>,
    last_accepted_config: Vec<String>,
    voting_config_exclusions: Vec<VotingExclusion>,
    #[serde(default)]
    op_seq: i64,
}

#[derive(Clone, Serialize, Deserialize)]
struct ReplicatedOp {
    seq: i64,
    req: ForwardedReq,
}

struct Inner {
    local: NodeInfo,
    cluster_uuid: String,
    term: i64,
    voted_for: String,
    manager_id: String,
    has_quorum: bool,
    last_leader_ping: Instant,
    election_timeout: Duration,
    peers: HashMap<String, NodeInfo>,
    peer_seen: HashMap<String, Instant>,
    committed_config: Vec<String>,
    accepted_config: Vec<String>,
    voting_exclusions: Vec<VotingExclusion>,
    op_seq: i64,
    op_log: Vec<ReplicatedOp>,
    syncing_op_log: bool,
    decom_attr: String,
    decom_value: String,
    detached: bool,
}

pub struct ClusterManager {
    cfg: Config,
    meta_path: Option<PathBuf>,
    inner: Mutex<Inner>,
    store: OnceLock<crate::http::Shared>,
}

fn random_node_id() -> String {
    let rng = SystemRandom::new();
    let mut buf = [0u8; 16];
    let _ = rng.fill(&mut buf);
    base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(buf)
}

fn random_election_timeout() -> Duration {
    let rng = SystemRandom::new();
    let mut buf = [0u8; 2];
    let _ = rng.fill(&mut buf);
    let n = u16::from_le_bytes(buf) as u64 % 400;
    Duration::from_millis(250 + n)
}

pub fn init(cfg: Config) -> Arc<ClusterManager> {
    let multi = !cfg.transport_addr.is_empty();
    let meta_path = cfg.data_dir.as_ref().map(|d| d.join("node_meta.json"));
    let mut meta: PersistedMeta = meta_path
        .as_ref()
        .and_then(|p| std::fs::read(p).ok())
        .and_then(|b| serde_json::from_slice(&b).ok())
        .unwrap_or_default();
    if meta.node_id.is_empty() {
        meta.node_id = if multi {
            random_node_id()
        } else {
            NODE_ID.to_string()
        };
    }
    if meta.cluster_uuid.is_empty() {
        meta.cluster_uuid = if multi {
            "_na_".to_string()
        } else {
            CLUSTER_UUID.to_string()
        };
    }
    if !multi && meta.term == 0 {
        meta.term = 1;
    }
    let local = NodeInfo {
        id: meta.node_id.clone(),
        name: cfg.node_name.clone(),
        roles: cfg.roles.clone(),
        attrs: cfg.attrs.clone(),
        http_addr: cfg.http_addr.clone(),
        transport_addr: cfg.transport_addr.clone(),
        cluster_name: cfg.cluster_name.clone(),
    };
    let mut peers = HashMap::new();
    let mut peer_seen = HashMap::new();
    peers.insert(local.id.clone(), local.clone());
    peer_seen.insert(local.id.clone(), Instant::now());
    let mut committed = meta.last_committed_config;
    let mut accepted = meta.last_accepted_config;
    let standalone_single = multi
        && cfg.seed_hosts.is_empty()
        && cfg.initial_manager_nodes.is_empty()
        && local.has_role("cluster_manager");
    let mut cluster_uuid = meta.cluster_uuid;
    let mut term = meta.term;
    let mut voted_for = meta.voted_for;
    if standalone_single {
        if cluster_uuid.is_empty() || cluster_uuid == "_na_" {
            cluster_uuid = random_node_id();
        }
        if term == 0 {
            term = 1;
        }
        voted_for = local.id.clone();
    }
    if (!multi || standalone_single) && local.has_role("cluster_manager") && committed.is_empty() {
        committed.push(local.id.clone());
        accepted.push(local.id.clone());
    }
    let mgr = Arc::new(ClusterManager {
        cfg,
        meta_path,
        store: OnceLock::new(),
        inner: Mutex::new(Inner {
            manager_id: if !multi || standalone_single {
                local.id.clone()
            } else {
                String::new()
            },
            has_quorum: !multi || standalone_single,
            local,
            cluster_uuid,
            term,
            voted_for,
            last_leader_ping: Instant::now(),
            election_timeout: random_election_timeout(),
            peers,
            peer_seen,
            committed_config: committed,
            accepted_config: accepted,
            voting_exclusions: meta.voting_config_exclusions,
            op_seq: meta.op_seq,
            op_log: Vec::new(),
            syncing_op_log: false,
            decom_attr: String::new(),
            decom_value: String::new(),
            detached: false,
        }),
    });
    if multi {
        mgr.save_meta();
    }
    let _ = CLUSTER.set(mgr.clone());
    mgr
}

pub fn snapshot() -> Snapshot {
    if let Some(mgr) = CLUSTER.get() {
        return mgr.snapshot();
    }
    let local = NodeInfo {
        id: NODE_ID.to_string(),
        name: NODE_NAME.to_string(),
        roles: vec![
            "cluster_manager".to_string(),
            "data".to_string(),
            "ingest".to_string(),
            "remote_cluster_client".to_string(),
        ],
        attrs: BTreeMap::new(),
        http_addr: String::new(),
        transport_addr: String::new(),
        cluster_name: CLUSTER_NAME.to_string(),
    };
    Snapshot {
        multi_node: false,
        cluster_name: CLUSTER_NAME.to_string(),
        cluster_uuid: CLUSTER_UUID.to_string(),
        term: 1,
        manager_id: NODE_ID.to_string(),
        has_quorum: true,
        nodes: vec![local.clone()],
        local,
        last_committed_config: vec![NODE_ID.to_string()],
        last_accepted_config: vec![NODE_ID.to_string()],
        voting_config_exclusions: vec![],
    }
}

impl ClusterManager {
    pub fn snapshot(&self) -> Snapshot {
        let g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        let mut nodes: Vec<NodeInfo> = g.peers.values().cloned().collect();
        nodes.sort_by(|a, b| a.name.cmp(&b.name));
        Snapshot {
            multi_node: !self.cfg.transport_addr.is_empty(),
            cluster_name: self.cfg.cluster_name.clone(),
            cluster_uuid: g.cluster_uuid.clone(),
            term: g.term,
            manager_id: g.manager_id.clone(),
            has_quorum: g.has_quorum,
            local: g.local.clone(),
            nodes,
            last_committed_config: g.committed_config.clone(),
            last_accepted_config: g.accepted_config.clone(),
            voting_config_exclusions: g.voting_exclusions.clone(),
        }
    }

    fn save_meta_locked(&self, g: &Inner) {
        let Some(path) = &self.meta_path else { return };
        if let Some(parent) = path.parent() {
            let _ = std::fs::create_dir_all(parent);
        }
        let meta = PersistedMeta {
            node_id: g.local.id.clone(),
            cluster_uuid: g.cluster_uuid.clone(),
            term: g.term,
            voted_for: g.voted_for.clone(),
            last_committed_config: g.committed_config.clone(),
            last_accepted_config: g.accepted_config.clone(),
            voting_config_exclusions: g.voting_exclusions.clone(),
            op_seq: g.op_seq,
        };
        if let Ok(raw) = serde_json::to_vec_pretty(&meta) {
            let tmp = path.with_extension("json.tmp");
            if std::fs::write(&tmp, &raw).is_ok() {
                let _ = std::fs::rename(&tmp, path);
            }
        }
    }

    fn save_meta(&self) {
        let g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        self.save_meta_locked(&g);
    }

    fn check_token(&self, headers: &HeaderMap) -> bool {
        if self.cfg.transport_token.is_empty() {
            return true;
        }
        let got = headers
            .get("x-slop-transport-token")
            .and_then(|v| v.to_str().ok())
            .unwrap_or("");
        ring::constant_time::verify_slices_are_equal(
            got.as_bytes(),
            self.cfg.transport_token.as_bytes(),
        )
        .is_ok()
    }

    pub async fn start(self: &Arc<Self>, store: crate::http::Shared) -> Result<(), String> {
        let _ = self.store.set(store);
        if self.cfg.transport_addr.is_empty() {
            return Ok(());
        }
        let listener = tokio::net::TcpListener::bind(&self.cfg.transport_addr)
            .await
            .map_err(|e| format!("transport listen {}: {e}", self.cfg.transport_addr))?;
        let app = Router::new()
            .route("/_transport/hello", get(handle_hello))
            .route("/_transport/vote", post(handle_vote))
            .route("/_transport/heartbeat", post(handle_heartbeat))
            .route("/_transport/apply", post(handle_apply))
            .route("/_transport/forward", post(handle_forward))
            .route("/_transport/oplog", get(handle_oplog))
            .with_state(self.clone());
        tokio::spawn(async move {
            let _ = axum::serve(listener, app).await;
        });
        let bg = self.clone();
        std::thread::spawn(move || {
            bg.discover_peers();
            loop {
                std::thread::sleep(Duration::from_millis(200));
                bg.step();
            }
        });
        Ok(())
    }

    fn do_rpc<T: for<'de> Deserialize<'de>>(
        &self,
        method: &str,
        addr: &str,
        path: &str,
        body: Option<&[u8]>,
    ) -> Option<T> {
        let sa: SocketAddr = addr.parse().ok()?;
        let mut stream = TcpStream::connect_timeout(&sa, Duration::from_millis(500)).ok()?;
        let _ = stream.set_read_timeout(Some(Duration::from_millis(800)));
        let _ = stream.set_write_timeout(Some(Duration::from_millis(800)));
        let body_bytes = body.unwrap_or(&[]);
        let mut req = format!(
            "{method} {path} HTTP/1.1\r\nHost: {addr}\r\nConnection: close\r\nContent-Length: {}\r\n",
            body_bytes.len()
        );
        if body.is_some() {
            req.push_str("Content-Type: application/json\r\n");
        }
        if !self.cfg.transport_token.is_empty() {
            req.push_str(&format!("X-Slop-Transport-Token: {}\r\n", self.cfg.transport_token));
        }
        req.push_str("\r\n");
        stream.write_all(req.as_bytes()).ok()?;
        if !body_bytes.is_empty() {
            stream.write_all(body_bytes).ok()?;
        }
        let mut resp = Vec::new();
        stream.read_to_end(&mut resp).ok()?;
        let split = resp.windows(4).position(|w| w == b"\r\n\r\n")?;
        let head = std::str::from_utf8(&resp[..split]).ok()?;
        if !head.starts_with("HTTP/1.1 200") && !head.starts_with("HTTP/1.0 200") {
            return None;
        }
        serde_json::from_slice(&resp[split + 4..]).ok()
    }

    fn discover_peers(&self) {
        let (detached, decom_attr, decom_val) = {
            let g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
            (g.detached, g.decom_attr.clone(), g.decom_value.clone())
        };
        if detached {
            return;
        }
        for addr in &self.cfg.seed_hosts {
            if addr == &self.cfg.transport_addr {
                continue;
            }
            let Some(resp) = self.do_rpc::<HelloResp>("GET", addr, "/_transport/hello", None) else {
                continue;
            };
            if resp.node.cluster_name != self.cfg.cluster_name || resp.node.id.is_empty() {
                continue;
            }
            if !decom_attr.is_empty()
                && resp.node.attrs.get(&decom_attr).map(|s| s.as_str()) == Some(decom_val.as_str())
            {
                continue;
            }
            let (existed, nid) = {
                let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
                let existed = g.peers.contains_key(&resp.node.id);
                let nid = resp.node.id.clone();
                g.peers.insert(resp.node.id.clone(), resp.node.clone());
                g.peer_seen.insert(resp.node.id, Instant::now());
                (existed, nid)
            };
            if !existed {
                self.notify_node_joined(&nid);
            }
        }
    }

    fn quorum_needed_locked(&self, g: &Inner) -> usize {
        let mut n = g.committed_config.len();
        if n == 0 {
            if !self.cfg.initial_manager_nodes.is_empty() {
                n = self.cfg.initial_manager_nodes.len();
            } else {
                n = g.peers.values().filter(|p| p.has_role("cluster_manager")).count();
            }
        }
        if n < 1 { 1 } else { n / 2 + 1 }
    }

    pub fn add_voting_exclusions(&self, names: &[String], ids: &[String]) {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        let mut existing: HashSet<String> = g
            .voting_exclusions
            .iter()
            .map(|e| format!("{}|{}", e.node_id, e.node_name))
            .collect();
        let mut add_excl = |e: VotingExclusion, list: &mut Vec<VotingExclusion>| {
            let k = format!("{}|{}", e.node_id, e.node_name);
            if existing.insert(k) {
                list.push(e);
            }
        };
        let peers_snapshot: Vec<NodeInfo> = g.peers.values().cloned().collect();
        let mut new_list = g.voting_exclusions.clone();
        for name in names {
            if let Some(p) = peers_snapshot.iter().find(|p| p.name == *name) {
                if !p.has_role("cluster_manager") {
                    continue;
                }
                add_excl(
                    VotingExclusion {
                        node_id: p.id.clone(),
                        node_name: p.name.clone(),
                    },
                    &mut new_list,
                );
            } else {
                add_excl(
                    VotingExclusion {
                        node_id: "_absent_".to_string(),
                        node_name: name.clone(),
                    },
                    &mut new_list,
                );
            }
        }
        for id in ids {
            if let Some(p) = peers_snapshot.iter().find(|p| p.id == *id) {
                if !p.has_role("cluster_manager") {
                    continue;
                }
                add_excl(
                    VotingExclusion {
                        node_id: p.id.clone(),
                        node_name: p.name.clone(),
                    },
                    &mut new_list,
                );
            } else {
                add_excl(
                    VotingExclusion {
                        node_id: id.clone(),
                        node_name: "_absent_".to_string(),
                    },
                    &mut new_list,
                );
            }
        }
        g.voting_exclusions = new_list;
        recompute_voting_config_locked(&mut g);
        let mgr_excluded = g
            .voting_exclusions
            .iter()
            .any(|e| !e.node_id.is_empty() && e.node_id == g.manager_id);
        if mgr_excluded {
            g.term += 1;
            if let Some(first) = g.committed_config.first().cloned() {
                g.manager_id = first;
                g.has_quorum = true;
                g.last_leader_ping = Instant::now();
            } else {
                g.manager_id.clear();
            }
        }
        self.save_meta_locked(&g);
    }

    pub fn clear_voting_exclusions(&self, wait_for_removal: bool) -> bool {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if wait_for_removal {
            for e in &g.voting_exclusions {
                if !e.node_id.is_empty()
                    && e.node_id != "_absent_"
                    && g.peers.contains_key(&e.node_id)
                {
                    return false;
                }
            }
        }
        g.voting_exclusions.clear();
        recompute_voting_config_locked(&mut g);
        self.save_meta_locked(&g);
        true
    }

    pub fn set_decommissioned_zone(&self, attr: &str, val: &str) -> Vec<String> {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        g.decom_attr = attr.to_string();
        g.decom_value = val.to_string();
        if g.local.attrs.get(attr).map(|s| s.as_str()) == Some(val) {
            g.detached = true;
            g.manager_id.clear();
            g.has_quorum = false;
            let local = g.local.clone();
            g.peers.clear();
            g.peer_seen.clear();
            g.peers.insert(local.id.clone(), local.clone());
            g.peer_seen.insert(local.id, Instant::now());
            return Vec::new();
        }
        let local_id = g.local.id.clone();
        let left_ids: Vec<String> = g
            .peers
            .iter()
            .filter(|(id, p)| {
                *id != &local_id && p.attrs.get(attr).map(|s| s.as_str()) == Some(val)
            })
            .map(|(id, _)| id.clone())
            .collect();
        for id in &left_ids {
            g.peers.remove(id);
            g.peer_seen.remove(id);
        }
        recompute_voting_config_locked(&mut g);
        if !g.manager_id.is_empty() && !g.peers.contains_key(&g.manager_id) {
            g.term += 1;
            if let Some(first) = g.committed_config.first().cloned() {
                g.manager_id = first;
                g.has_quorum = true;
                g.last_leader_ping = Instant::now();
            } else {
                g.manager_id.clear();
            }
        }
        self.save_meta_locked(&g);
        left_ids
    }

    pub fn clear_decommissioned_zone(&self) {
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        g.decom_attr.clear();
        g.decom_value.clear();
        g.detached = false;
    }

    fn step(&self) {
        self.discover_peers();
        let (detached, is_manager, is_eligible, timed_out) = {
            let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
            if g.detached {
                return;
            }
            let is_mgr = g.manager_id == g.local.id;
            if !is_mgr && !g.manager_id.is_empty() && g.last_leader_ping.elapsed() > Duration::from_millis(1500) {
                g.manager_id.clear();
                g.has_quorum = false;
            }
            let local_excluded = g.voting_exclusions.iter().any(|e| e.node_id == g.local.id);
            (
                g.detached,
                is_mgr,
                g.local.has_role("cluster_manager") && !local_excluded,
                g.last_leader_ping.elapsed() > g.election_timeout,
            )
        };
        if detached {
            return;
        }
        if is_manager {
            self.send_heartbeats();
            return;
        }
        if is_eligible && timed_out {
            self.run_election();
        }
    }

    fn run_election(&self) {
        let (term, req_bytes, targets, needed) = {
            let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
            g.manager_id.clear();
            g.has_quorum = false;
            g.term += 1;
            let term = g.term;
            g.voted_for = g.local.id.clone();
            g.last_leader_ping = Instant::now();
            g.election_timeout = random_election_timeout();
            self.save_meta_locked(&g);
            let targets: Vec<NodeInfo> = g
                .peers
                .values()
                .filter(|p| p.id != g.local.id && p.has_role("cluster_manager") && !p.transport_addr.is_empty())
                .cloned()
                .collect();
            let req = VoteReq {
                term,
                candidate_id: g.local.id.clone(),
                candidate_name: g.local.name.clone(),
                cluster_name: self.cfg.cluster_name.clone(),
            };
            let needed = self.quorum_needed_locked(&g);
            (term, serde_json::to_vec(&req).unwrap_or_default(), targets, needed)
        };

        let mut votes = 1usize;
        for p in targets {
            if let Some(resp) = self.do_rpc::<VoteResp>("POST", &p.transport_addr, "/_transport/vote", Some(&req_bytes)) {
                if resp.term > term {
                    let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
                    if resp.term > g.term {
                        g.term = resp.term;
                        g.voted_for.clear();
                        self.save_meta_locked(&g);
                    }
                    return;
                }
                if resp.vote_granted {
                    votes += 1;
                }
            }
        }
        if votes < needed {
            return;
        }
        {
            let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
            if g.term != term {
                return;
            }
            g.manager_id = g.local.id.clone();
            g.has_quorum = true;
            if g.cluster_uuid == "_na_" || g.cluster_uuid.is_empty() {
                g.cluster_uuid = random_node_id();
            }
            recompute_voting_config_locked(&mut g);
            self.save_meta_locked(&g);
        }
        self.send_heartbeats();
    }

    fn notify_node_left(&self, id: &str) {
        if let Some(shared) = self.store.get() {
            let mut store = shared.write().unwrap_or_else(|e| e.into_inner());
            crate::http::allocation_api::on_node_left(&mut store, id);
        }
    }

    fn notify_node_joined(&self, id: &str) {
        if let Some(shared) = self.store.get() {
            let mut store = shared.write().unwrap_or_else(|e| e.into_inner());
            crate::http::allocation_api::on_node_joined(&mut store, id);
        }
    }

    fn send_heartbeats(&self) {
        let (req_term, req_bytes, targets, needed, left_ids) = {
            let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
            if g.manager_id != g.local.id {
                return;
            }
            let local_id = g.local.id.clone();
            let stale: Vec<String> = g
                .peer_seen
                .iter()
                .filter(|(id, seen)| *id != &local_id && seen.elapsed() > Duration::from_millis(1500))
                .map(|(id, _)| id.clone())
                .collect();
            for id in &stale {
                g.peers.remove(id);
                g.peer_seen.remove(id);
            }
            recompute_voting_config_locked(&mut g);
            self.save_meta_locked(&g);
            let mut nodes: Vec<NodeInfo> = g.peers.values().cloned().collect();
            nodes.sort_by(|a, b| a.name.cmp(&b.name));
            let req = HeartbeatReq {
                term: g.term,
                manager_id: g.manager_id.clone(),
                cluster_name: self.cfg.cluster_name.clone(),
                cluster_uuid: g.cluster_uuid.clone(),
                nodes,
                committed_config: g.committed_config.clone(),
                accepted_config: g.accepted_config.clone(),
                voting_exclusions: g.voting_exclusions.clone(),
                leader_op_seq: g.op_seq,
            };
            let targets: Vec<NodeInfo> = g
                .peers
                .values()
                .filter(|p| p.id != g.local.id && !p.transport_addr.is_empty())
                .cloned()
                .collect();
            let needed = self.quorum_needed_locked(&g);
            (g.term, serde_json::to_vec(&req).unwrap_or_default(), targets, needed, stale)
        };
        for id in &left_ids {
            self.notify_node_left(id);
        }

        let mut acked_eligible = 1usize;
        for p in targets {
            if let Some(resp) =
                self.do_rpc::<HeartbeatResp>("POST", &p.transport_addr, "/_transport/heartbeat", Some(&req_bytes))
            {
                if resp.term > req_term {
                    let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
                    if resp.term > g.term {
                        g.term = resp.term;
                        g.voted_for.clear();
                        g.manager_id.clear();
                        g.has_quorum = false;
                        self.save_meta_locked(&g);
                    }
                    return;
                }
                if resp.ok {
                    let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
                    g.peers.insert(resp.node.id.clone(), resp.node.clone());
                    g.peer_seen.insert(resp.node.id, Instant::now());
                    if p.has_role("cluster_manager") {
                        acked_eligible += 1;
                    }
                }
            }
        }
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if g.manager_id == g.local.id {
            if acked_eligible < needed {
                g.has_quorum = false;
                g.manager_id.clear();
            } else {
                g.has_quorum = true;
                g.last_leader_ping = Instant::now();
            }
        }
    }
}

fn recompute_voting_config_locked(g: &mut Inner) {
    let excluded: HashSet<&str> = g.voting_exclusions.iter().map(|e| e.node_id.as_str()).collect();
    let mut eligible: Vec<String> = g
        .peers
        .values()
        .filter(|p| p.has_role("cluster_manager") && !excluded.contains(p.id.as_str()))
        .map(|p| p.id.clone())
        .collect();
    eligible.sort();
    if !eligible.is_empty() {
        g.committed_config = eligible.clone();
        g.accepted_config = eligible;
    }
}

#[derive(Serialize, Deserialize)]
struct HelloResp {
    node: NodeInfo,
    cluster_uuid: String,
    term: i64,
    manager_id: String,
    #[serde(default)]
    node_count: usize,
}

#[derive(Serialize, Deserialize)]
struct VoteReq {
    term: i64,
    candidate_id: String,
    candidate_name: String,
    cluster_name: String,
}

#[derive(Serialize, Deserialize)]
struct VoteResp {
    term: i64,
    vote_granted: bool,
}

#[derive(Serialize, Deserialize)]
struct HeartbeatReq {
    term: i64,
    manager_id: String,
    cluster_name: String,
    cluster_uuid: String,
    nodes: Vec<NodeInfo>,
    committed_config: Vec<String>,
    accepted_config: Vec<String>,
    voting_exclusions: Vec<VotingExclusion>,
    #[serde(default)]
    leader_op_seq: i64,
}

#[derive(Serialize, Deserialize)]
struct HeartbeatResp {
    ok: bool,
    term: i64,
    node: NodeInfo,
}

async fn handle_hello(State(mgr): State<Arc<ClusterManager>>, headers: HeaderMap) -> Response {
    if !mgr.check_token(&headers) {
        return StatusCode::UNAUTHORIZED.into_response();
    }
    let g = mgr.inner.lock().unwrap_or_else(|e| e.into_inner());
    if g.detached {
        return StatusCode::SERVICE_UNAVAILABLE.into_response();
    }
    Json(HelloResp {
        node: g.local.clone(),
        cluster_uuid: g.cluster_uuid.clone(),
        term: g.term,
        manager_id: g.manager_id.clone(),
        node_count: g.peers.len().max(1),
    })
    .into_response()
}

pub fn probe_remote(transport_addr: &str) -> Option<(String, usize)> {
    let mgr = CLUSTER.get()?;
    let resp: HelloResp = mgr.do_rpc("GET", transport_addr, "/_transport/hello", None)?;
    if resp.node.http_addr.is_empty() {
        return None;
    }
    let nc = if resp.node_count < 1 { 1 } else { resp.node_count };
    Some((resp.node.http_addr, nc))
}

pub fn remote_http_request(
    http_addr: &str,
    method: &str,
    path_and_query: &str,
    body: &[u8],
) -> Option<(u16, Vec<u8>)> {
    let sa: SocketAddr = http_addr.parse().ok()?;
    let mut stream = TcpStream::connect_timeout(&sa, Duration::from_millis(800)).ok()?;
    let _ = stream.set_read_timeout(Some(Duration::from_secs(5)));
    let _ = stream.set_write_timeout(Some(Duration::from_secs(2)));
    let mut req = format!(
        "{method} {path_and_query} HTTP/1.1\r\nHost: {http_addr}\r\nConnection: close\r\nContent-Length: {}\r\n",
        body.len()
    );
    if !body.is_empty() {
        req.push_str("Content-Type: application/json\r\n");
    }
    req.push_str("\r\n");
    stream.write_all(req.as_bytes()).ok()?;
    if !body.is_empty() {
        stream.write_all(body).ok()?;
    }
    let mut resp = Vec::new();
    stream.read_to_end(&mut resp).ok()?;
    let split = resp.windows(4).position(|w| w == b"\r\n\r\n")?;
    let head = std::str::from_utf8(&resp[..split]).ok()?;
    let status_line = head.lines().next()?;
    let status: u16 = status_line.split_whitespace().nth(1)?.parse().ok()?;
    let is_chunked = head
        .lines()
        .any(|l| l.to_ascii_lowercase().starts_with("transfer-encoding:") && l.to_ascii_lowercase().contains("chunked"));
    let raw_body = &resp[split + 4..];
    if !is_chunked {
        return Some((status, raw_body.to_vec()));
    }
    let mut decoded = Vec::new();
    let mut i = 0;
    while i < raw_body.len() {
        let Some(crlf) = raw_body[i..].windows(2).position(|w| w == b"\r\n") else {
            break;
        };
        let size_str = std::str::from_utf8(&raw_body[i..i + crlf]).ok()?.trim();
        let size_hex = size_str.split(';').next().unwrap_or(size_str).trim();
        let sz = usize::from_str_radix(size_hex, 16).ok()?;
        i += crlf + 2;
        if sz == 0 {
            break;
        }
        if i + sz > raw_body.len() {
            decoded.extend_from_slice(&raw_body[i..]);
            break;
        }
        decoded.extend_from_slice(&raw_body[i..i + sz]);
        i += sz + 2;
    }
    Some((status, decoded))
}

async fn handle_vote(
    State(mgr): State<Arc<ClusterManager>>,
    headers: HeaderMap,
    Json(req): Json<VoteReq>,
) -> Response {
    if !mgr.check_token(&headers) {
        return StatusCode::UNAUTHORIZED.into_response();
    }
    let mut g = mgr.inner.lock().unwrap_or_else(|e| e.into_inner());
    if req.cluster_name != mgr.cfg.cluster_name || !g.local.has_role("cluster_manager") {
        return Json(VoteResp { term: g.term, vote_granted: false }).into_response();
    }
    if req.term > g.term {
        g.term = req.term;
        g.voted_for.clear();
        if g.manager_id == g.local.id {
            g.manager_id.clear();
            g.has_quorum = false;
        }
    }
    let mut granted = false;
    if req.term == g.term && (g.voted_for.is_empty() || g.voted_for == req.candidate_id) {
        g.voted_for = req.candidate_id;
        g.last_leader_ping = Instant::now();
        granted = true;
        mgr.save_meta_locked(&g);
    }
    Json(VoteResp { term: g.term, vote_granted: granted }).into_response()
}

async fn handle_heartbeat(
    State(mgr): State<Arc<ClusterManager>>,
    headers: HeaderMap,
    Json(req): Json<HeartbeatReq>,
) -> Response {
    if !mgr.check_token(&headers) {
        return StatusCode::UNAUTHORIZED.into_response();
    }
    let (resp, left_ids, joined_ids, sync_leader) = {
        let mut g = mgr.inner.lock().unwrap_or_else(|e| e.into_inner());
        if g.detached || req.cluster_name != mgr.cfg.cluster_name || req.term < g.term {
            return Json(HeartbeatResp { ok: false, term: g.term, node: g.local.clone() }).into_response();
        }
        let changed = req.term != g.term
            || req.cluster_uuid != g.cluster_uuid
            || g.committed_config != req.committed_config;
        if req.term > g.term {
            g.term = req.term;
            g.voted_for.clear();
        }
        g.manager_id = req.manager_id.clone();
        g.cluster_uuid = req.cluster_uuid;
        g.has_quorum = true;
        g.last_leader_ping = Instant::now();
        let now = Instant::now();
        let mut next_peers = HashMap::new();
        let mut next_seen = HashMap::new();
        next_peers.insert(g.local.id.clone(), g.local.clone());
        next_seen.insert(g.local.id.clone(), now);
        let mut leader_addr = String::new();
        for n in req.nodes {
            if n.id == req.manager_id {
                leader_addr = n.transport_addr.clone();
            }
            next_seen.insert(n.id.clone(), now);
            next_peers.insert(n.id.clone(), n);
        }
        let left_ids: Vec<String> = g
            .peers
            .keys()
            .filter(|id| !next_peers.contains_key(*id))
            .cloned()
            .collect();
        let joined_ids: Vec<String> = next_peers
            .keys()
            .filter(|id| !g.peers.contains_key(*id))
            .cloned()
            .collect();
        g.peers = next_peers;
        g.peer_seen = next_seen;
        g.committed_config = req.committed_config;
        g.accepted_config = req.accepted_config;
        g.voting_exclusions = req.voting_exclusions;
        if changed {
            mgr.save_meta_locked(&g);
        }
        let sync_leader = if req.leader_op_seq > g.op_seq && !g.syncing_op_log && !leader_addr.is_empty() {
            g.syncing_op_log = true;
            Some(leader_addr)
        } else {
            None
        };
        (
            HeartbeatResp { ok: true, term: g.term, node: g.local.clone() },
            left_ids,
            joined_ids,
            sync_leader,
        )
    };
    for id in &left_ids {
        mgr.notify_node_left(id);
    }
    for id in &joined_ids {
        mgr.notify_node_joined(id);
    }
    if let Some(addr) = sync_leader {
        let m = mgr.clone();
        tokio::spawn(async move {
            m.catch_up_op_log(addr).await;
        });
    }
    Json(resp).into_response()
}

pub fn is_mutating_request(method: &str, path: &str) -> bool {
    if matches!(method, "GET" | "HEAD" | "OPTIONS") {
        return false;
    }
    let parts: Vec<&str> = path.trim_matches('/').split('/').collect();
    if parts.is_empty() || parts[0].is_empty() {
        return false;
    }
    let op = if !parts[0].starts_with('_') && parts.len() >= 2 {
        parts[1]
    } else {
        parts[0]
    };
    if matches!(
        op,
        "_search"
            | "_msearch"
            | "_count"
            | "_mget"
            | "_analyze"
            | "_validate"
            | "_explain"
            | "_field_caps"
            | "_search_shards"
            | "_render"
            | "_termvectors"
            | "_mtermvectors"
            | "_rank_eval"
    ) {
        return false;
    }
    if path.starts_with("/_cluster/allocation/explain")
        || path.starts_with("/_plugins/_security/authinfo")
        || path.starts_with("/_search/scroll")
        || path.starts_with("/_search/point_in_time")
    {
        return false;
    }
    true
}

#[derive(Clone, Serialize, Deserialize)]
struct ForwardedReq {
    #[serde(default)]
    seq: i64,
    #[serde(default)]
    forwarded: bool,
    method: String,
    request_uri: String,
    content_type: String,
    body: Vec<u8>,
}

#[derive(Clone, Serialize, Deserialize)]
struct ForwardedResp {
    status: u16,
    content_type: String,
    body: Vec<u8>,
}

impl ClusterManager {
    async fn exec_local(&self, f: ForwardedReq) -> ForwardedResp {
        let Some(store) = self.store.get().cloned() else {
            return ForwardedResp {
                status: 503,
                content_type: "application/json; charset=UTF-8".into(),
                body: b"{\"error\":{\"type\":\"unavailable\",\"reason\":\"store not ready\"},\"status\":503}".to_vec(),
            };
        };
        let mut builder = axum::http::Request::builder()
            .method(f.method.as_str())
            .uri(f.request_uri.as_str())
            .header("x-slop-internal", "1");
        if f.forwarded {
            builder = builder.header("x-slop-forwarded", "1");
        }
        if !f.content_type.is_empty() {
            builder = builder.header("content-type", f.content_type.as_str());
        }
        let req = builder
            .body(axum::body::Body::from(f.body))
            .unwrap();
        let resp = crate::http::handle_plain(store, req).await;
        let status = resp.status().as_u16();
        let content_type = resp
            .headers()
            .get("content-type")
            .and_then(|v| v.to_str().ok())
            .unwrap_or("application/json; charset=UTF-8")
            .to_string();
        let body = axum::body::to_bytes(resp.into_body(), usize::MAX)
            .await
            .unwrap_or_default()
            .to_vec();
        ForwardedResp {
            status,
            content_type,
            body,
        }
    }

    async fn coordinate_as_manager(self: &Arc<Self>, f: ForwardedReq) -> ForwardedResp {
        let snap = self.snapshot();
        if snap.manager_id.is_empty() || !snap.has_quorum {
            return ForwardedResp {
                status: 503,
                content_type: "application/json; charset=UTF-8".into(),
                body: br#"{"error":{"root_cause":[{"type":"cluster_manager_not_discovered_exception","reason":null}],"type":"cluster_manager_not_discovered_exception","reason":null},"status":503}"#.to_vec(),
            };
        }
        if snap.manager_id != snap.local.id {
            if let Some(mgr) = snap.node_by_id(&snap.manager_id) {
                if !mgr.transport_addr.is_empty() {
                    let mgr_addr = mgr.transport_addr.clone();
                    let mut fwd = f.clone();
                    fwd.forwarded = true;
                    let raw = serde_json::to_vec(&fwd).unwrap_or_default();
                    let me = self.clone();
                    if let Ok(Some(out)) = tokio::task::spawn_blocking(move || {
                        me.do_rpc::<ForwardedResp>("POST", &mgr_addr, "/_transport/forward", Some(&raw))
                    })
                    .await
                    {
                        return out;
                    }
                }
            }
            return ForwardedResp {
                status: 503,
                content_type: "application/json; charset=UTF-8".into(),
                body: br#"{"error":{"root_cause":[{"type":"cluster_manager_not_discovered_exception","reason":null}],"type":"cluster_manager_not_discovered_exception","reason":null},"status":503}"#.to_vec(),
            };
        }
        let mut f = f;
        let resp = self.exec_local(f.clone()).await;
        if resp.status < 400 {
            {
                let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
                g.op_seq += 1;
                f.seq = g.op_seq;
                g.op_log.push(ReplicatedOp {
                    seq: f.seq,
                    req: f.clone(),
                });
                self.save_meta_locked(&g);
            }
            let raw = serde_json::to_vec(&f).unwrap_or_default();
            let mut handles = Vec::new();
            for p in snap.nodes {
                if p.id == snap.local.id || p.transport_addr.is_empty() {
                    continue;
                }
                let me = self.clone();
                let addr = p.transport_addr;
                let payload = raw.clone();
                handles.push(tokio::task::spawn_blocking(move || {
                    let _ = me.do_rpc::<ForwardedResp>("POST", &addr, "/_transport/apply", Some(&payload));
                }));
            }
            for h in handles {
                let _ = h.await;
            }
        }
        resp
    }

    async fn catch_up_op_log(self: Arc<Self>, leader_addr: String) {
        let since = {
            let g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
            g.op_seq
        };
        let me = self.clone();
        let path = format!("/_transport/oplog?since={since}");
        let ops = tokio::task::spawn_blocking(move || {
            me.do_rpc::<Vec<ReplicatedOp>>("GET", &leader_addr, &path, None)
        })
        .await
        .ok()
        .flatten();
        if let Some(ops) = ops {
            for op in ops {
                let already = {
                    let g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
                    op.seq <= g.op_seq
                };
                if already {
                    continue;
                }
                self.exec_local(op.req.clone()).await;
                let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
                if op.seq > g.op_seq {
                    g.op_seq = op.seq;
                    g.op_log.push(op);
                    self.save_meta_locked(&g);
                }
            }
        }
        let mut g = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        g.syncing_op_log = false;
    }
}

async fn handle_oplog(
    State(mgr): State<Arc<ClusterManager>>,
    headers: HeaderMap,
    axum::extract::RawQuery(raw_q): axum::extract::RawQuery,
) -> Response {
    if !mgr.check_token(&headers) {
        return StatusCode::UNAUTHORIZED.into_response();
    }
    let since: i64 = raw_q
        .as_deref()
        .unwrap_or("")
        .split('&')
        .find_map(|p| p.strip_prefix("since="))
        .and_then(|v| v.parse().ok())
        .unwrap_or(0);
    let ops: Vec<ReplicatedOp> = {
        let g = mgr.inner.lock().unwrap_or_else(|e| e.into_inner());
        g.op_log.iter().filter(|op| op.seq > since).cloned().collect()
    };
    Json(ops).into_response()
}

async fn handle_apply(
    State(mgr): State<Arc<ClusterManager>>,
    headers: HeaderMap,
    Json(req): Json<ForwardedReq>,
) -> Response {
    if !mgr.check_token(&headers) {
        return StatusCode::UNAUTHORIZED.into_response();
    }
    let seq = req.seq;
    let resp = mgr.exec_local(req.clone()).await;
    if seq > 0 {
        let mut g = mgr.inner.lock().unwrap_or_else(|e| e.into_inner());
        if seq > g.op_seq {
            g.op_seq = seq;
            g.op_log.push(ReplicatedOp { seq, req });
            mgr.save_meta_locked(&g);
        }
    }
    Json(resp).into_response()
}

async fn handle_forward(
    State(mgr): State<Arc<ClusterManager>>,
    headers: HeaderMap,
    Json(req): Json<ForwardedReq>,
) -> Response {
    if !mgr.check_token(&headers) {
        return StatusCode::UNAUTHORIZED.into_response();
    }
    Json(mgr.coordinate_as_manager(req).await).into_response()
}

pub async fn coordinate_write(
    method: &str,
    request_uri: &str,
    content_type: &str,
    body: Vec<u8>,
) -> Option<Response> {
    let mgr = CLUSTER.get()?.clone();
    if mgr.cfg.transport_addr.is_empty() {
        return None;
    }
    let resp = mgr
        .coordinate_as_manager(ForwardedReq {
            seq: 0,
            forwarded: false,
            method: method.to_string(),
            request_uri: request_uri.to_string(),
            content_type: content_type.to_string(),
            body,
        })
        .await;
    let mut out = Response::builder()
        .status(StatusCode::from_u16(resp.status).unwrap_or(StatusCode::INTERNAL_SERVER_ERROR))
        .body(axum::body::Body::from(resp.body))
        .unwrap();
    if !resp.content_type.is_empty() {
        if let Ok(hv) = resp.content_type.parse() {
            out.headers_mut().insert("content-type", hv);
        }
    }
    out.headers_mut()
        .insert("x-opensearch-version", "OpenSearch/3.9.0 (opensearch)".parse().unwrap());
    Some(out)
}
