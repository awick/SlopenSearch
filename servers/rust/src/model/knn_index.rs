// Compact contiguous Vec<f32> vector storage + HNSW ANN graph index for
// knn_vector fields, matching OpenSearch's k-NN scoring and tie-breaking.

use crate::mapping::knn::{f32r, source_vector_into};
use crate::model::Index;
use rayon::prelude::*;
use std::cmp::Ordering;
use std::collections::{BinaryHeap, HashMap};
use std::sync::{Arc, RwLock};

const HNSW_BUILD_THRESHOLD: usize = 50_000;

#[derive(Clone, Debug)]
pub struct KnnHit {
    pub doc_id: String,
    pub slot: usize,
    pub dist: f64,
    pub score: f64,
}

#[derive(Clone, Copy, PartialEq, Eq)]
struct CacheStamp {
    docs_len: usize,
    order_len: usize,
    pending_len: usize,
    index_total: i64,
    delete_total: i64,
    seg_gen: i64,
    seq_len: usize,
}

#[derive(Clone, PartialEq, Eq, Hash)]
struct CacheKey {
    field: String,
    space: String,
    m: usize,
    ef_c: usize,
}

#[derive(Default)]
struct KnnCache {
    stamp: Option<CacheStamp>,
    entries: HashMap<CacheKey, Arc<KnnVectorIndex>>,
}

/// Shared, lazily populated k-NN vector index cache attached to an `Index`.
/// Cloning an `Index` (e.g. for PIT/scroll snapshots) starts with a fresh cache.
#[derive(Default)]
pub struct SharedKnnIndex(RwLock<KnnCache>);

impl Clone for SharedKnnIndex {
    fn clone(&self) -> Self {
        SharedKnnIndex(RwLock::new(KnnCache::default()))
    }
}

pub struct KnnVectorIndex {
    pub dim: usize,
    pub space: String,
    pub data: Vec<f32>,
    pub norms: Vec<f64>,
    pub doc_ids: Vec<String>,
    pub positions: Vec<usize>,
    pub pos_to_slot: Vec<u32>,
    pub id_to_slot: HashMap<String, usize>,
    hnsw: Option<HnswGraph>,
}

impl Index {
    fn knn_stamp(&self) -> CacheStamp {
        CacheStamp {
            docs_len: self.docs.len(),
            order_len: self.order.len(),
            pending_len: self.pending.len(),
            index_total: self.index_total,
            delete_total: self.delete_total,
            seg_gen: self.seg_gen,
            seq_len: self.seq_nos.len(),
        }
    }

    /// Returns (lazily building and caching) the compact f32 + HNSW vector
    /// index for `(field, space)`.
    pub fn knn_vector_index(
        &self,
        field: &str,
        space: &str,
        m: usize,
        ef_construction: usize,
    ) -> Arc<KnnVectorIndex> {
        let m = if m < 2 { 16 } else { m };
        let ef_c = if ef_construction == 0 {
            100
        } else {
            ef_construction
        };
        let key = CacheKey {
            field: field.to_string(),
            space: space.to_string(),
            m,
            ef_c,
        };
        let stamp = self.knn_stamp();
        {
            let guard = self.knn_index.0.read().unwrap();
            if guard.stamp == Some(stamp) {
                if let Some(vi) = guard.entries.get(&key) {
                    return Arc::clone(vi);
                }
            }
        }
        let vi = Arc::new(build_knn_vector_index(self, field, space, m, ef_c));
        {
            let mut guard = self.knn_index.0.write().unwrap();
            if guard.stamp != Some(stamp) {
                guard.entries.clear();
                guard.stamp = Some(stamp);
            }
            guard.entries.insert(key, Arc::clone(&vi));
        }
        vi
    }
}

fn build_knn_vector_index(
    idx: &Index,
    field: &str,
    space: &str,
    m: usize,
    ef_construction: usize,
) -> KnnVectorIndex {
    let mut dim = 0usize;
    let mut data: Vec<f32> = Vec::new();
    let mut norms: Vec<f64> = Vec::new();
    let mut doc_ids: Vec<String> = Vec::new();
    let mut positions: Vec<usize> = Vec::new();
    let mut pos_to_slot: Vec<u32> = vec![u32::MAX; idx.order.len()];
    let mut id_to_slot: HashMap<String, usize> = HashMap::new();
    let mut scratch: Vec<f64> = Vec::new();

    for (pos, id) in idx.order.iter().enumerate() {
        if idx.pending.contains(id) {
            continue;
        }
        let Some(doc) = idx.docs.get(id) else {
            continue;
        };
        if source_vector_into(doc, field, &mut scratch).is_none() || scratch.is_empty() {
            continue;
        }
        if dim == 0 {
            dim = scratch.len();
            data.reserve(idx.order.len() * dim);
            doc_ids.reserve(idx.order.len());
            positions.reserve(idx.order.len());
            if space == "cosinesimil" {
                norms.reserve(idx.order.len());
            }
        }
        if scratch.len() != dim {
            continue;
        }
        let mut norm_sq = 0.0f64;
        for &v in &scratch {
            let f = v as f32;
            data.push(f);
            if space == "cosinesimil" {
                let d = f as f64;
                norm_sq += d * d;
            }
        }
        let slot = doc_ids.len();
        id_to_slot.insert(id.clone(), slot);
        doc_ids.push(id.clone());
        positions.push(pos);
        pos_to_slot[pos] = slot as u32;
        if space == "cosinesimil" {
            norms.push(norm_sq);
        }
    }

    let mut vi = KnnVectorIndex {
        dim,
        space: space.to_string(),
        data,
        norms,
        doc_ids,
        positions,
        pos_to_slot,
        id_to_slot,
        hnsw: None,
    };
    if vi.doc_ids.len() > HNSW_BUILD_THRESHOLD && vi.dim > 0 {
        vi.hnsw = Some(build_hnsw(&vi, m, ef_construction));
    }
    vi
}

pub fn query_norm(space: &str, q: &[f64]) -> f64 {
    if space != "cosinesimil" {
        return 0.0;
    }
    q.iter().map(|x| x * x).sum::<f64>()
}

impl KnnVectorIndex {
    pub fn len(&self) -> usize {
        self.doc_ids.len()
    }

    #[cfg(test)]
    pub fn has_hnsw(&self) -> bool {
        self.hnsw.is_some()
    }

    #[inline]
    pub fn vector_at(&self, slot: usize) -> &[f32] {
        let off = slot * self.dim;
        &self.data[off..off + self.dim]
    }

    /// Returns `(raw_distance, opensearch_score)` for query `q` against `slot`.
    /// Note: `raw_distance` is always smaller-is-closer (`1 - cos` for
    /// cosinesimil, `-ip` for innerproduct, squared L2 for l2, etc.).
    #[inline]
    pub fn distance_and_score(&self, q: &[f64], q_norm: f64, slot: usize) -> (f64, f64) {
        let v = self.vector_at(slot);
        match self.space.as_str() {
            "cosinesimil" => {
                let mut dot = 0.0f64;
                for (a, &b) in q.iter().zip(v.iter()) {
                    dot += a * (b as f64);
                }
                let nb = self.norms[slot];
                let cos = if q_norm > 0.0 && nb > 0.0 {
                    dot / (q_norm * nb).sqrt()
                } else {
                    0.0
                };
                (1.0 - cos, f32r((1.0 + cos) / 2.0))
            }
            "innerproduct" => {
                let mut ip = 0.0f64;
                for (a, &b) in q.iter().zip(v.iter()) {
                    ip += a * (b as f64);
                }
                let sc = if ip >= 0.0 {
                    f32r(1.0 + ip)
                } else {
                    f32r(1.0 / (1.0 - ip))
                };
                (-ip, sc)
            }
            "hamming" => {
                let mut bits = 0u32;
                for (&a, &b) in q.iter().zip(v.iter()) {
                    let x = ((a as i8) as u8) ^ ((b as i8) as u8);
                    bits += x.count_ones();
                }
                let d = bits as f64;
                (d, f32r(1.0 / (1.0 + d)))
            }
            "l1" => {
                let mut s = 0.0f64;
                for (&a, &b) in q.iter().zip(v.iter()) {
                    s += (a - b as f64).abs();
                }
                (s, f32r(1.0 / (1.0 + s)))
            }
            "linf" => {
                let mut s = 0.0f64;
                for (&a, &b) in q.iter().zip(v.iter()) {
                    let diff = (a - b as f64).abs();
                    if diff > s {
                        s = diff;
                    }
                }
                (s, f32r(1.0 / (1.0 + s)))
            }
            _ => {
                // l2 (squared Euclidean)
                let mut s = 0.0f64;
                for (&a, &b) in q.iter().zip(v.iter()) {
                    let diff = a - b as f64;
                    s += diff * diff;
                }
                (s, f32r(1.0 / (1.0 + s)))
            }
        }
    }

    #[inline]
    fn dist_slots(&self, a: usize, b: usize) -> f64 {
        let va = self.vector_at(a);
        let vb = self.vector_at(b);
        match self.space.as_str() {
            "cosinesimil" => {
                let mut dot = 0.0f64;
                for (&x, &y) in va.iter().zip(vb.iter()) {
                    dot += (x as f64) * (y as f64);
                }
                let na = self.norms[a];
                let nb = self.norms[b];
                if na > 0.0 && nb > 0.0 {
                    1.0 - dot / (na * nb).sqrt()
                } else {
                    1.0
                }
            }
            "innerproduct" => {
                let mut ip = 0.0f64;
                for (&x, &y) in va.iter().zip(vb.iter()) {
                    ip += (x as f64) * (y as f64);
                }
                -ip
            }
            "hamming" => {
                let mut bits = 0u32;
                for (&x, &y) in va.iter().zip(vb.iter()) {
                    bits += (((x as i8) as u8) ^ ((y as i8) as u8)).count_ones();
                }
                bits as f64
            }
            "l1" => {
                let mut s = 0.0f64;
                for (&x, &y) in va.iter().zip(vb.iter()) {
                    s += ((x as f64) - (y as f64)).abs();
                }
                s
            }
            "linf" => {
                let mut s = 0.0f64;
                for (&x, &y) in va.iter().zip(vb.iter()) {
                    let diff = ((x as f64) - (y as f64)).abs();
                    if diff > s {
                        s = diff;
                    }
                }
                s
            }
            _ => {
                let mut s = 0.0f64;
                for (&x, &y) in va.iter().zip(vb.iter()) {
                    let diff = (x as f64) - (y as f64);
                    s += diff * diff;
                }
                s
            }
        }
    }

    pub fn search_top_k(&self, q: &[f64], k: usize, ef_search: usize) -> Vec<KnnHit> {
        let n = self.doc_ids.len();
        if n == 0 || k == 0 || q.len() != self.dim {
            return Vec::new();
        }
        let qn = query_norm(&self.space, q);
        if let Some(ref g) = self.hnsw {
            if k < n / 2 {
                let ef = ef_search.max(k).max(256);
                return g.search(self, q, qn, k, ef);
            }
        }
        self.exact_scan_top_k(q, qn, k)
    }

    /// Exact top-k over a pre-filtered slice of `idx.order` positions.
    pub fn search_top_k_filtered_positions(
        &self,
        q: &[f64],
        k: usize,
        positions: &[usize],
    ) -> Vec<KnnHit> {
        if self.doc_ids.is_empty() || k == 0 || q.len() != self.dim || positions.is_empty() {
            return Vec::new();
        }
        let qn = query_norm(&self.space, q);
        if self.space == "l2" {
            let q32: Vec<f32> = q.iter().map(|&x| x as f32).collect();
            let mut heap: BinaryHeap<WorstHit> = BinaryHeap::with_capacity(k.min(positions.len()) + 1);
            for &pos in positions {
                if pos >= self.pos_to_slot.len() {
                    continue;
                }
                let raw_slot = self.pos_to_slot[pos];
                if raw_slot == u32::MAX {
                    continue;
                }
                let slot = raw_slot as usize;
                let dist = l2_dist_f32(&q32, self.vector_at(slot)) as f64;
                if !dist.is_finite() {
                    continue;
                }
                let score = f32r(1.0 / (1.0 + dist));
                if heap.len() < k {
                    heap.push(WorstHit { slot, dist, score });
                } else if let Some(worst) = heap.peek() {
                    if score > worst.score || (score == worst.score && slot < worst.slot) {
                        heap.pop();
                        heap.push(WorstHit { slot, dist, score });
                    }
                }
            }
            return self.finalize_heap(heap);
        }
        let mut heap: BinaryHeap<WorstHit> = BinaryHeap::with_capacity(k.min(positions.len()) + 1);
        for &pos in positions {
            if pos >= self.pos_to_slot.len() {
                continue;
            }
            let raw_slot = self.pos_to_slot[pos];
            if raw_slot == u32::MAX {
                continue;
            }
            let slot = raw_slot as usize;
            let (dist, score) = self.distance_and_score(q, qn, slot);
            if !dist.is_finite() || !score.is_finite() {
                continue;
            }
            if heap.len() < k {
                heap.push(WorstHit { slot, dist, score });
            } else if let Some(worst) = heap.peek() {
                if score > worst.score || (score == worst.score && slot < worst.slot) {
                    heap.pop();
                    heap.push(WorstHit { slot, dist, score });
                }
            }
        }
        self.finalize_heap(heap)
    }

    pub fn exact_scan_top_k(&self, q: &[f64], qn: f64, k: usize) -> Vec<KnnHit> {
        let n = self.doc_ids.len();
        let k = k.min(n);
        if k == 0 {
            return Vec::new();
        }
        if self.space == "l2" {
            let q32: Vec<f32> = q.iter().map(|&x| x as f32).collect();
            let dim = self.dim;
            let data = &self.data;
            let scan_range = |start: usize, end: usize| -> BinaryHeap<WorstHit> {
                let mut heap: BinaryHeap<WorstHit> = BinaryHeap::with_capacity(k + 1);
                let mut cutoff_dist = f32::INFINITY;
                for slot in start..end {
                    let off = slot * dim;
                    let dist_f32 = l2_dist_f32(&q32, &data[off..off + dim]);
                    if !dist_f32.is_finite() {
                        continue;
                    }
                    if heap.len() == k && dist_f32 > cutoff_dist {
                        continue;
                    }
                    let dist = dist_f32 as f64;
                    let score = f32r(1.0 / (1.0 + dist));
                    if heap.len() < k {
                        heap.push(WorstHit { slot, dist, score });
                        if heap.len() == k {
                            cutoff_dist = heap.peek().unwrap().dist as f32;
                        }
                    } else if let Some(worst) = heap.peek() {
                        if score > worst.score || (score == worst.score && slot < worst.slot) {
                            heap.pop();
                            heap.push(WorstHit { slot, dist, score });
                            cutoff_dist = heap.peek().unwrap().dist as f32;
                        }
                    }
                }
                heap
            };
            if n >= 4096 {
                const CHUNK: usize = 2048;
                let chunks: Vec<usize> = (0..n).step_by(CHUNK).collect();
                let heaps: Vec<BinaryHeap<WorstHit>> = chunks
                    .into_par_iter()
                    .map(|start| scan_range(start, (start + CHUNK).min(n)))
                    .collect();
                let mut merged: BinaryHeap<WorstHit> = BinaryHeap::with_capacity(k + 1);
                for h in heaps {
                    for item in h {
                        if merged.len() < k {
                            merged.push(item);
                        } else if let Some(worst) = merged.peek() {
                            if item.score > worst.score
                                || (item.score == worst.score && item.slot < worst.slot)
                            {
                                merged.pop();
                                merged.push(item);
                            }
                        }
                    }
                }
                return self.finalize_heap(merged);
            }
            return self.finalize_heap(scan_range(0, n));
        }
        let mut heap: BinaryHeap<WorstHit> = BinaryHeap::with_capacity(k + 1);
        for slot in 0..n {
            let (dist, score) = self.distance_and_score(q, qn, slot);
            if !dist.is_finite() || !score.is_finite() {
                continue;
            }
            if heap.len() < k {
                heap.push(WorstHit { slot, dist, score });
            } else if let Some(worst) = heap.peek() {
                if score > worst.score || (score == worst.score && slot < worst.slot) {
                    heap.pop();
                    heap.push(WorstHit { slot, dist, score });
                }
            }
        }
        self.finalize_heap(heap)
    }

    fn finalize_heap(&self, heap: BinaryHeap<WorstHit>) -> Vec<KnnHit> {
        let mut out: Vec<KnnHit> = heap
            .into_iter()
            .map(|w| KnnHit {
                doc_id: self.doc_ids[w.slot].clone(),
                slot: w.slot,
                dist: w.dist,
                score: w.score,
            })
            .collect();
        out.sort_by(|a, b| {
            b.score
                .partial_cmp(&a.score)
                .unwrap_or(Ordering::Equal)
                .then_with(|| a.slot.cmp(&b.slot))
        });
        out
    }
}

#[inline]
fn l2_dist_f32(q: &[f32], v: &[f32]) -> f32 {
    let mut s0 = 0.0f32;
    let mut s1 = 0.0f32;
    let mut s2 = 0.0f32;
    let mut s3 = 0.0f32;
    let mut qc = q.chunks_exact(4);
    let mut vc = v.chunks_exact(4);
    for (a, b) in (&mut qc).zip(&mut vc) {
        let d0 = a[0] - b[0];
        let d1 = a[1] - b[1];
        let d2 = a[2] - b[2];
        let d3 = a[3] - b[3];
        s0 += d0 * d0;
        s1 += d1 * d1;
        s2 += d2 * d2;
        s3 += d3 * d3;
    }
    let mut s = (s0 + s1) + (s2 + s3);
    for (&a, &b) in qc.remainder().iter().zip(vc.remainder().iter()) {
        let d = a - b;
        s += d * d;
    }
    s
}

// Max-heap ordered so the *worst* hit (lowest score, or highest slot on tie) is on top.
#[derive(Clone, Copy)]
struct WorstHit {
    slot: usize,
    dist: f64,
    score: f64,
}

impl PartialEq for WorstHit {
    fn eq(&self, other: &Self) -> bool {
        self.slot == other.slot && self.score.to_bits() == other.score.to_bits()
    }
}
impl Eq for WorstHit {}
impl PartialOrd for WorstHit {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}
impl Ord for WorstHit {
    fn cmp(&self, other: &Self) -> Ordering {
        other
            .score
            .partial_cmp(&self.score)
            .unwrap_or(Ordering::Equal)
            .then_with(|| self.slot.cmp(&other.slot))
    }
}

// ---------------------------------------------------------------- HNSW graph

struct HnswGraph {
    m: usize,
    m_max0: usize,
    ef_c: usize,
    ml: f64,
    entry: usize,
    max_level: usize,
    levels: Vec<Vec<Vec<u32>>>,
}

#[derive(Clone, Copy)]
struct MinDist {
    slot: usize,
    dist: f64,
}
impl PartialEq for MinDist {
    fn eq(&self, other: &Self) -> bool {
        self.slot == other.slot && self.dist.to_bits() == other.dist.to_bits()
    }
}
impl Eq for MinDist {}
impl PartialOrd for MinDist {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}
impl Ord for MinDist {
    fn cmp(&self, other: &Self) -> Ordering {
        other
            .dist
            .partial_cmp(&self.dist)
            .unwrap_or(Ordering::Equal)
            .then_with(|| other.slot.cmp(&self.slot))
    }
}

#[derive(Clone, Copy)]
struct MaxDist {
    slot: usize,
    dist: f64,
}
impl PartialEq for MaxDist {
    fn eq(&self, other: &Self) -> bool {
        self.slot == other.slot && self.dist.to_bits() == other.dist.to_bits()
    }
}
impl Eq for MaxDist {}
impl PartialOrd for MaxDist {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}
impl Ord for MaxDist {
    fn cmp(&self, other: &Self) -> Ordering {
        self.dist
            .partial_cmp(&other.dist)
            .unwrap_or(Ordering::Equal)
            .then_with(|| self.slot.cmp(&other.slot))
    }
}

fn splitmix64(mut x: u64) -> u64 {
    x = x.wrapping_add(0x9e3779b97f4a7c15);
    x = (x ^ (x >> 30)).wrapping_mul(0xbf58476d1ce4e5b9);
    x = (x ^ (x >> 27)).wrapping_mul(0x94d049bb133111eb);
    x ^ (x >> 31)
}

fn build_hnsw(vi: &KnnVectorIndex, m: usize, ef_c: usize) -> HnswGraph {
    let m = m.max(2);
    let ef_c = ef_c.max(m);
    let n = vi.doc_ids.len();
    let mut g = HnswGraph {
        m,
        m_max0: m * 2,
        ef_c,
        ml: 1.0 / (m as f64).ln(),
        entry: 0,
        max_level: 0,
        levels: vec![Vec::new(); n],
    };

    let mut visited = vec![0u32; n];
    let mut visit_tag = 0u32;

    for node in 0..n {
        let u = ((splitmix64((node as u64) + 1) >> 11) + 1) as f64 / ((1u64 << 53) + 1) as f64;
        let lvl = ((-u.ln() * g.ml).floor() as usize).min(16);
        g.levels[node] = vec![Vec::new(); lvl + 1];
        if node == 0 {
            g.entry = 0;
            g.max_level = lvl;
            continue;
        }

        let mut ep = g.entry;
        let mut ep_dist = vi.dist_slots(node, ep);
        for lc in (lvl + 1..=g.max_level).rev() {
            let mut changed = true;
            while changed {
                changed = false;
                if lc < g.levels[ep].len() {
                    for &nb in &g.levels[ep][lc] {
                        let d = vi.dist_slots(node, nb as usize);
                        if d < ep_dist {
                            ep_dist = d;
                            ep = nb as usize;
                            changed = true;
                        }
                    }
                }
            }
        }

        let top_layer = lvl.min(g.max_level);
        for lc in (0..=top_layer).rev() {
            visit_tag = visit_tag.wrapping_add(1);
            let cands = g.search_layer_by_slot(vi, node, ep, g.ef_c, lc, &mut visited, visit_tag);
            if let Some(first) = cands.first() {
                ep = first.slot;
            }
            let m_max = if lc == 0 { g.m_max0 } else { g.m };
            let nbs: Vec<u32> = cands.iter().take(m_max).map(|c| c.slot as u32).collect();
            g.levels[node][lc] = nbs.clone();

            for nb_u in nbs {
                let nb = nb_u as usize;
                if lc >= g.levels[nb].len() {
                    continue;
                }
                g.levels[nb][lc].push(node as u32);
                if g.levels[nb][lc].len() > m_max {
                    let mut scored: Vec<(u32, f64)> = g.levels[nb][lc]
                        .iter()
                        .map(|&x| (x, vi.dist_slots(nb, x as usize)))
                        .collect();
                    scored.sort_by(|a, b| a.1.partial_cmp(&b.1).unwrap_or(Ordering::Equal));
                    g.levels[nb][lc] = scored.into_iter().take(m_max).map(|(x, _)| x).collect();
                }
            }
        }

        if lvl > g.max_level {
            g.entry = node;
            g.max_level = lvl;
        }
    }
    g
}

impl HnswGraph {
    fn search_layer_by_slot(
        &self,
        vi: &KnnVectorIndex,
        query_slot: usize,
        ep: usize,
        ef: usize,
        layer: usize,
        visited: &mut [u32],
        tag: u32,
    ) -> Vec<MaxDist> {
        let d0 = vi.dist_slots(query_slot, ep);
        visited[ep] = tag;
        let mut cands = BinaryHeap::new();
        cands.push(MinDist { slot: ep, dist: d0 });
        let mut results = BinaryHeap::new();
        results.push(MaxDist { slot: ep, dist: d0 });

        while let Some(cur) = cands.pop() {
            if results.len() >= ef && cur.dist > results.peek().unwrap().dist {
                break;
            }
            if layer < self.levels[cur.slot].len() {
                for &nb_u in &self.levels[cur.slot][layer] {
                    let nb = nb_u as usize;
                    if visited[nb] == tag {
                        continue;
                    }
                    visited[nb] = tag;
                    let d = vi.dist_slots(query_slot, nb);
                    if results.len() < ef || d < results.peek().unwrap().dist {
                        cands.push(MinDist { slot: nb, dist: d });
                        results.push(MaxDist { slot: nb, dist: d });
                        if results.len() > ef {
                            results.pop();
                        }
                    }
                }
            }
        }

        let mut out: Vec<MaxDist> = results.into_vec();
        out.sort_by(|a, b| a.dist.partial_cmp(&b.dist).unwrap_or(Ordering::Equal));
        out
    }

    fn search(
        &self,
        vi: &KnnVectorIndex,
        q: &[f64],
        qn: f64,
        k: usize,
        ef: usize,
    ) -> Vec<KnnHit> {
        let mut ep = self.entry;
        let (mut ep_dist, _) = vi.distance_and_score(q, qn, ep);
        for lc in (1..=self.max_level).rev() {
            let mut changed = true;
            while changed {
                changed = false;
                if lc < self.levels[ep].len() {
                    for &nb in &self.levels[ep][lc] {
                        let (d, _) = vi.distance_and_score(q, qn, nb as usize);
                        if d < ep_dist {
                            ep_dist = d;
                            ep = nb as usize;
                            changed = true;
                        }
                    }
                }
            }
        }

        let n = vi.doc_ids.len();
        let mut visited = vec![0u64; (n + 63) / 64];
        let set_visited = |vis: &mut [u64], s: usize| -> bool {
            let w = s >> 6;
            let b = 1u64 << (s & 63);
            if vis[w] & b != 0 {
                return false;
            }
            vis[w] |= b;
            true
        };

        set_visited(&mut visited, ep);
        let mut cands = BinaryHeap::new();
        cands.push(MinDist {
            slot: ep,
            dist: ep_dist,
        });
        let mut results = BinaryHeap::new();
        results.push(MaxDist {
            slot: ep,
            dist: ep_dist,
        });

        while let Some(cur) = cands.pop() {
            if results.len() >= ef && cur.dist > results.peek().unwrap().dist {
                break;
            }
            for &nb_u in &self.levels[cur.slot][0] {
                let nb = nb_u as usize;
                if !set_visited(&mut visited, nb) {
                    continue;
                }
                let (d, _) = vi.distance_and_score(q, qn, nb);
                if results.len() < ef || d < results.peek().unwrap().dist {
                    cands.push(MinDist { slot: nb, dist: d });
                    results.push(MaxDist { slot: nb, dist: d });
                    if results.len() > ef {
                        results.pop();
                    }
                }
            }
        }

        let mut hits: Vec<KnnHit> = results
            .into_iter()
            .map(|c| {
                let (dist, score) = vi.distance_and_score(q, qn, c.slot);
                KnnHit {
                    doc_id: vi.doc_ids[c.slot].clone(),
                    slot: c.slot,
                    dist,
                    score,
                }
            })
            .collect();
        hits.sort_by(|a, b| {
            b.score
                .partial_cmp(&a.score)
                .unwrap_or(Ordering::Equal)
                .then_with(|| a.slot.cmp(&b.slot))
        });
        hits.truncate(k);
        hits
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use std::collections::HashSet;

    #[test]
    fn knn_vector_index_small_exact_and_hnsw_recall() {
        let mut small = Index::skeleton("small_vec");
        let vecs = [
            vec![0.0, 0.0, 0.0],
            vec![1.0, 0.0, 0.0],
            vec![0.0, 2.0, 0.0],
            vec![5.0, 5.0, 5.0],
        ];
        for (i, v) in vecs.iter().enumerate() {
            let id = format!("d{}", i);
            small.order.push(id.clone());
            small.docs.insert(id, json!({"v": v}));
        }
        let vi = small.knn_vector_index("v", "l2", 16, 100);
        assert!(!vi.has_hnsw());
        let hits = vi.search_top_k(&[0.9, 0.0, 0.0], 2, 0);
        assert_eq!(hits.len(), 2);
        assert_eq!(hits[0].doc_id, "d1");
        assert_eq!(hits[1].doc_id, "d0");

        let mut large = Index::skeleton("large_vec");
        let n = 600usize;
        let dim = 8usize;
        for i in 0..n {
            let id = format!("v{}", i);
            let arr: Vec<f64> = (0..dim)
                .map(|d| (((i * dim + d) as f64) * 0.37).sin() * 10.0)
                .collect();
            large.order.push(id.clone());
            large.docs.insert(id, json!({"v": arr}));
        }
        let mut lvi = build_knn_vector_index(&large, "v", "l2", 16, 100);
        assert!(!lvi.has_hnsw());
        lvi.hnsw = Some(build_hnsw(&lvi, 16, 100));
        assert!(lvi.has_hnsw());
        let q = [1.0, -2.0, 3.0, -4.0, 0.5, 1.5, -0.5, 2.5];
        let hnsw_hits = lvi.search_top_k(&q, 10, 100);
        let exact_hits = lvi.exact_scan_top_k(&q, 0.0, 10);
        let exact_set: HashSet<&str> = exact_hits.iter().map(|h| h.doc_id.as_str()).collect();
        let matched = hnsw_hits
            .iter()
            .filter(|h| exact_set.contains(h.doc_id.as_str()))
            .count();
        assert!(matched >= 9, "HNSW recall@10 = {}/10, want >= 9", matched);
    }
}
