//! Terms columns: the values a `terms` aggregation reads per document,
//! cached per index content (see docs/engine-design.md).
//!
//! `terms_agg` asks `doc_field_values` for the values of every document and
//! keys its buckets by their string. That is a function of the stored
//! document, the mapping and the field, so it is computed once per index
//! content version into a column by doc number (the values interned: the
//! distinct raw values, and the bucket key of each) and the bucketing reads
//! the column. Buckets are created in the order the documents first show
//! their value, from that first raw value, as the scan does.

use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use serde_json::Value;

use crate::jsonv::value_to_string;
use crate::model::Index;

struct Column {
    /// Distinct raw values, and the bucket (key string) of each.
    raw: Vec<Value>,
    group: Vec<u32>,
    /// Bucket key strings.
    ids: Vec<String>,
    /// Cached numeric sort key per group when all distinct values are finite numbers.
    num_keys: Option<Vec<f64>>,
    /// Values of doc number `d`: `tids[offsets[d]..offsets[d + 1]]`.
    offsets: Vec<u32>,
    tids: Vec<u32>,
}

static COLUMNS: Mutex<Vec<(String, Arc<Column>)>> = Mutex::new(Vec::new());

fn column(idx: &Index, field: &str, version: u64) -> Option<Arc<Column>> {
    crate::search::index::with_doc_ids(idx, |v, ids| {
        if v != version {
            return None;
        }
        let key = format!("{}\u{1}{}\u{1}{}\u{1}{}\u{1}{}", idx.uuid, v, idx.mappings.generation(), idx.settings.generation(), field);
        if let Some(c) = COLUMNS.lock().unwrap_or_else(|e| e.into_inner()).iter().find(|e| e.0 == key) {
            return Some(c.1.clone());
        }
        use rayon::prelude::*;
        let vals: Vec<Vec<Value>> = ids
            .par_iter()
            .with_min_len(2048)
            .map(|id| {
                let Some(id) = id else { return Vec::new() };
                let Some(doc) = idx.docs.get(id) else { return Vec::new() };
                super::doc_field_values_at(idx, doc, Some(id), field, "")
            })
            .collect();
        let mut col = Column { raw: Vec::new(), group: Vec::new(), ids: Vec::new(), num_keys: None, offsets: Vec::with_capacity(vals.len() + 1), tids: Vec::new() };
        let mut by_raw: HashMap<(String, String), u32> = HashMap::new();
        let mut by_id: HashMap<String, u32> = HashMap::new();
        col.offsets.push(0);
        for dv in vals {
            for v in dv {
                let id = value_to_string(&v).unwrap_or_default();
                let rk = (id.clone(), v.to_string());
                let tid = match by_raw.get(&rk) {
                    Some(t) => *t,
                    None => {
                        let g = match by_id.get(&id) {
                            Some(g) => *g,
                            None => {
                                col.ids.push(id.clone());
                                by_id.insert(id, (col.ids.len() - 1) as u32);
                                (col.ids.len() - 1) as u32
                            }
                        };
                        col.raw.push(v);
                        col.group.push(g);
                        let t = (col.raw.len() - 1) as u32;
                        by_raw.insert(rk, t);
                        t
                    }
                };
                col.tids.push(tid);
            }
            col.offsets.push(col.tids.len() as u32);
        }
        // Pre-compute numeric sort keys per group when every group's first raw value is a finite number.
        let mut nkeys = vec![f64::NAN; col.ids.len()];
        let mut all_num = !col.ids.is_empty();
        for (tid, &g) in col.group.iter().enumerate() {
            let gi = g as usize;
            if nkeys[gi].is_nan() {
                if let Some(f) = crate::jsonv::to_f64(&col.raw[tid]).filter(|f| f.is_finite()) {
                    nkeys[gi] = f;
                } else {
                    all_num = false;
                    break;
                }
            }
        }
        if all_num {
            col.num_keys = Some(nkeys);
        }
        let col = Arc::new(col);
        let mut cache = COLUMNS.lock().unwrap_or_else(|e| e.into_inner());
        let stale = format!("{}\u{1}", idx.uuid);
        let live = format!("{}\u{1}{}\u{1}", idx.uuid, v);
        cache.retain(|e| !e.0.starts_with(&stale) || e.0.starts_with(&live));
        if cache.len() >= 16 {
            cache.remove(0);
        }
        cache.push((key, col.clone()));
        Some(col)
    })?
}

/// One bucket: its raw value, optional key string for merging empty buckets,
/// and any collected documents (with their doc numbers) in document order.
pub(super) struct Group<'a> {
    pub id: Option<String>,
    pub raw: Value,
    pub count: usize,
    pub docs: Vec<&'a Value>,
    pub nums: Vec<u32>,
}

pub(super) struct FastBuckets<'a> {
    pub version: u64,
    /// In the order the documents first show them.
    pub groups: Vec<Group<'a>>,
}

/// The buckets of the documents `docs` for `field`, when their doc numbers
/// are known (root documents or a registered bucket).
pub(super) fn bucket_docs<'a>(
    idx: &Index,
    docs: &[&'a Value],
    field: &str,
    collect_docs: bool,
    include_empty: bool,
) -> Option<FastBuckets<'a>> {
    let (version, nums) = super::docs_numbers(docs)?;
    let col = column(idx, field, version)?;
    let mut slot: Vec<u32> = vec![u32::MAX; col.ids.len()];
    let mut groups: Vec<Group<'a>> = Vec::new();
    for (i, d) in docs.iter().enumerate() {
        let n = *nums.get(i)? as usize;
        let (lo, hi) = (*col.offsets.get(n)? as usize, *col.offsets.get(n + 1)? as usize);
        for &tid in &col.tids[lo..hi] {
            let g = col.group[tid as usize] as usize;
            if slot[g] == u32::MAX {
                slot[g] = groups.len() as u32;
                groups.push(Group {
                    id: include_empty.then(|| col.ids[g].clone()),
                    raw: col.raw[tid as usize].clone(),
                    count: 0,
                    docs: Vec::new(),
                    nums: Vec::new(),
                });
            }
            let b = &mut groups[slot[g] as usize];
            b.count += 1;
            if collect_docs {
                b.docs.push(*d);
                b.nums.push(n as u32);
            }
        }
    }
    Some(FastBuckets { version, groups })
}

/// Fast path for `terms` aggregation with default order (`_count desc, _key asc`),
/// no include/exclude/missing/script/format/keyed, and either no sub-aggregations
/// or a single simple numeric `sum` sub-aggregation.
/// Avoids allocating per-bucket `Vec<&Value>`/`Vec<u32>`/`TermBucket` for all groups.
pub(super) struct FastSimpleTerms {
    pub buckets: Vec<(Value, usize, Option<f64>)>,
    pub sum_other: usize,
}

pub(super) fn simple_terms(
    idx: &Index,
    docs: &[&Value],
    field: &str,
    numeric_field: bool,
    sum_field: Option<&str>,
    size: usize,
    min_doc_count: i64,
) -> Option<FastSimpleTerms> {
    let (version, nums) = super::docs_numbers(docs)?;
    let col = column(idx, field, version)?;
    let sum_col = match sum_field {
        Some(sf) => {
            let skel = crate::search::script_ctx::skeleton(idx);
            let dc = crate::search::index::with_doc_ids(idx, |v, ids| {
                if v != version {
                    return None;
                }
                crate::search::painless_doc::doc_column(&skel, idx, v, ids, sf)
            })??;
            if dc.kind != "Longs" && dc.kind != "Doubles" {
                return None;
            }
            Some(dc)
        }
        None => None,
    };

    let ng = col.ids.len();
    let mut counts: Vec<u32> = vec![0; ng];
    let mut first_tid: Vec<u32> = vec![u32::MAX; ng];
    let mut sums: Vec<f64> = if sum_col.is_some() { vec![0.0; ng] } else { Vec::new() };

    if let Some(sc) = &sum_col {
        use crate::painless::fast::CV;
        for &n_u32 in nums.iter() {
            let n = n_u32 as usize;
            let (lo, hi) = (*col.offsets.get(n)? as usize, *col.offsets.get(n + 1)? as usize);
            if lo == hi {
                continue;
            }
            let svals = sc.vals(n);
            let doc_sum = if svals.len() == 1 {
                match svals[0] {
                    CV::L(v) => v as f64,
                    CV::D(v) => v,
                    _ => 0.0,
                }
            } else {
                let mut acc = 0.0;
                for &cv in svals {
                    match cv {
                        CV::L(v) => acc += v as f64,
                        CV::D(v) => acc += v,
                        _ => {}
                    }
                }
                acc
            };
            for &tid in &col.tids[lo..hi] {
                let g = col.group[tid as usize] as usize;
                if first_tid[g] == u32::MAX {
                    first_tid[g] = tid;
                }
                counts[g] += 1;
                sums[g] += doc_sum;
            }
        }
    } else {
        for &n_u32 in nums.iter() {
            let n = n_u32 as usize;
            let (lo, hi) = (*col.offsets.get(n)? as usize, *col.offsets.get(n + 1)? as usize);
            for &tid in &col.tids[lo..hi] {
                let g = col.group[tid as usize] as usize;
                if first_tid[g] == u32::MAX {
                    first_tid[g] = tid;
                }
                counts[g] += 1;
            }
        }
    }

    let min_c = min_doc_count.max(1) as u32;
    let mut eligible: Vec<(u32, u32)> = Vec::new();
    for (g, &c) in counts.iter().enumerate() {
        if c >= min_c {
            eligible.push((g as u32, c));
        }
    }

    let mut sum_other = 0usize;
    if numeric_field {
        let nkeys = col.num_keys.as_ref()?;
        let cmp = |a: &(u32, u32), b: &(u32, u32)| {
            b.1.cmp(&a.1)
                .then_with(|| nkeys[a.0 as usize].total_cmp(&nkeys[b.0 as usize]))
                .then_with(|| a.0.cmp(&b.0))
        };
        if size < eligible.len() {
            eligible.select_nth_unstable_by(size, cmp);
            sum_other = eligible[size..].iter().map(|e| e.1 as usize).sum();
            eligible.truncate(size);
        }
        eligible.sort_unstable_by(cmp);
    } else {
        let ids = &col.ids;
        let cmp = |a: &(u32, u32), b: &(u32, u32)| {
            b.1.cmp(&a.1)
                .then_with(|| ids[a.0 as usize].cmp(&ids[b.0 as usize]))
                .then_with(|| a.0.cmp(&b.0))
        };
        if size < eligible.len() {
            eligible.select_nth_unstable_by(size, cmp);
            sum_other = eligible[size..].iter().map(|e| e.1 as usize).sum();
            eligible.truncate(size);
        }
        eligible.sort_unstable_by(cmp);
    }

    let mut buckets = Vec::with_capacity(eligible.len());
    for (g, c) in eligible {
        let tid = first_tid[g as usize] as usize;
        let sum_val = sum_col.as_ref().map(|_| sums[g as usize]);
        buckets.push((col.raw[tid].clone(), c as usize, sum_val));
    }
    Some(FastSimpleTerms { buckets, sum_other })
}
