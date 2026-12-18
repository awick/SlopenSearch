//! Top-k for field sorts (see docs/engine-design.md).
//!
//! A search sorted by fields whose response only reads one page needs the
//! first `from + size` hits in sort order, not every hit sorted. The sort
//! cell of a document (`compute_sort_cell`: the value the comparator reads,
//! with missing values, `mode` and conversions applied) depends only on the
//! document and the sort spec, so it is computed once per index content and
//! spec into a *sort column* (by doc number) and reused by later searches.
//! Selection compares the cells exactly as the general sort does (integer
//! cells as `i128`, the rest with `cmp_sort_cells`, descending order reversed
//! for present values, ties by index order, which is what the stable sort of
//! the hits in index order gives), and `search_after` filters with the
//! comparison of `sort_after_gt`. The selected hits then go through the
//! general sort and rendering, so the response is the same.

use std::cmp::Ordering;
use std::sync::{Arc, Mutex};

use serde_json::Value;

use crate::model::{Index, Store};
use crate::search::sort::{cmp_sort_cells, compare_sort_values, compute_sort_cell, sort_after_value, MultiHit, SortSpec};

/// One document's sort cell for a spec, with its integer key.
pub(crate) struct Cell {
    pub cell: (bool, Value),
    pub int: Option<i128>,
}

fn int_key(v: &Value) -> Option<i128> {
    match v {
        Value::Number(n) => n.as_i64().map(i128::from).or_else(|| n.as_u64().map(i128::from)),
        _ => None,
    }
}

pub(crate) struct SortCol {
    pub cells: Vec<Option<Cell>>,
    /// Compact flat `i64` column when every live document has a present `i64` value
    /// (zero missing values, fits in `i64`), enabling register-speed top-k selection.
    pub flat_i64: Option<Vec<i64>>,
}

type Column = Arc<SortCol>;

static COLUMNS: Mutex<Vec<(String, Column)>> = Mutex::new(Vec::new());

/// What a field sort's cells depend on besides the document.
fn spec_key(sp: &SortSpec) -> String {
    format!(
        "{}\u{1}{}\u{1}{:?}\u{1}{:?}\u{1}{:?}\u{1}{:?}\u{1}{:?}",
        sp.field, sp.desc, sp.mode, sp.missing, sp.unmapped_type, sp.numeric_type, sp.nested_filter
    )
}

/// The sort column of field spec `sp` over the documents of `idx` (None:
/// index-backed execution is off, or some cell is an error, which the
/// general sort reports).
fn column(store: &Store, idx_name: &str, idx: &Index, sp: &SortSpec) -> Option<(u64, Column)> {
    crate::search::index::with_doc_ids(idx, |version, ids| {
        let key = format!(
            "{}\u{1}{}\u{1}{}\u{1}{}\u{1}{}",
            idx.uuid,
            version,
            idx.mappings.generation(),
            idx.settings.generation(),
            spec_key(sp)
        );
        if let Some(c) = COLUMNS.lock().unwrap_or_else(|e| e.into_inner()).iter().find(|e| e.0 == key) {
            return Some((version, c.1.clone()));
        }
        use rayon::prelude::*;
        let cells: Result<Vec<Option<Cell>>, ()> = ids
            .par_iter()
            .with_min_len(2048)
            .map(|id| {
                let Some(id) = id else { return Ok(None) };
                let Some(doc) = idx.docs.get(id) else { return Ok(None) };
                let h = MultiHit { idx_name, id, doc, score: 0.0, pos: 0, named: Vec::new() };
                match compute_sort_cell(store, &h, sp) {
                    Ok(cell) => {
                        let int = int_key(&cell.1);
                        Ok(Some(Cell { cell, int }))
                    }
                    Err(_) => Err(()),
                }
            })
            .collect();
        let cells = cells.ok()?;
        let mut flat = Vec::with_capacity(cells.len());
        let mut all_i64 = !cells.is_empty();
        for c in &cells {
            match c {
                Some(cell) if !cell.cell.0 => {
                    if let Some(v) = cell.int.and_then(|x| i64::try_from(x).ok()) {
                        flat.push(v);
                    } else {
                        all_i64 = false;
                        break;
                    }
                }
                None => flat.push(0),
                _ => {
                    all_i64 = false;
                    break;
                }
            }
        }
        let col: Column = Arc::new(SortCol {
            cells,
            flat_i64: all_i64.then_some(flat),
        });
        let mut cache = COLUMNS.lock().unwrap_or_else(|e| e.into_inner());
        cache.retain(|e| !e.0.starts_with(&format!("{}\u{1}", idx.uuid)) || e.0.split('\u{1}').nth(1) == Some(&version.to_string()));
        if cache.len() >= 16 {
            cache.remove(0);
        }
        cache.push((key, col.clone()));
        Some((version, col))
    })?
}

/// Whether the sort specs are ones this module selects for: fields (not
/// nested) and `_doc`.
pub(crate) fn eligible(specs: &[SortSpec]) -> bool {
    !specs.is_empty()
        && specs.iter().all(|sp| match sp.kind {
            0 => sp.nested.is_none() && !sp.field.is_empty() && !sp.field.starts_with('_'),
            4 => true,
            _ => false,
        })
}

pub(crate) struct SortCandidate {
    pub position: usize,
    pub doc: u32,
    pub score: f32,
}

/// The page, the number of hits before the cursor, and the highest score
/// among hits after the cursor.
pub(crate) struct Selected {
    pub positions: Vec<usize>,
    pub count: usize,
    pub max_score: f32,
}

fn record_score(max: &mut f32, score: f32) -> Option<()> {
    // The general path handles scores outside float range and preserves the
    // sign of zero when computing the maximum in sorted order.
    if !score.is_finite() || (score == 0.0 && score.is_sign_negative()) {
        return None;
    }
    *max = (*max).max(score);
    Some(())
}

/// Selects the page from the matching documents. None delegates to the
/// general sort.
pub(crate) fn select(
    store: &Store,
    idx_name: &str,
    idx: &Index,
    version: u64,
    cand: &[SortCandidate],
    specs: &[SortSpec],
    after: Option<&[Value]>,
    skip: usize,
    want: usize,
    track_scores: bool,
) -> Option<Selected> {
    let mut max_score = f32::NEG_INFINITY;
    let mut cols: Vec<Option<Column>> = Vec::with_capacity(specs.len());
    for sp in specs {
        if sp.kind == 0 {
            let (v, c) = column(store, idx_name, idx, sp)?;
            if v != version {
                return None;
            }
            cols.push(Some(c));
        } else {
            cols.push(None);
        }
    }
    // Fast path: single-field flat i64 column (e.g. population / geonameid asc/desc + search_after).
    if specs.len() == 1 && specs[0].kind == 0 {
        if let Some(col) = cols[0].as_ref() {
            if let Some(flat) = col.flat_i64.as_deref() {
                let desc = specs[0].desc;
                let after_i64: Option<Option<i64>> = match after {
                    None => Some(None),
                    Some(a) if a.len() == 1 => {
                        let v = sort_after_value(&a[0], &specs[0]).unwrap_or(Value::Null);
                        int_key(&v).and_then(|x| i64::try_from(x).ok()).map(Some)
                    }
                    _ => None,
                };
                if let Some(after_v) = after_i64 {
                    if want == 0 {
                        return Some(Selected { positions: Vec::new(), count: cand.len(), max_score });
                    }
                    let cap = (2 * want.max(16)).min(cand.len() + 1);
                    let mut kept: Vec<(i64, usize)> = Vec::with_capacity(cap);
                    let mut has_bar = false;
                    let mut bar_val = 0i64;
                    let mut bar_pos = 0usize;
                    if !desc {
                        let cmp_asc = |a: &(i64, usize), b: &(i64, usize)| a.0.cmp(&b.0).then_with(|| a.1.cmp(&b.1));
                        for &SortCandidate { position: pos, doc, score } in cand {
                            let v = *flat.get(doc as usize)?;
                            if let Some(av) = after_v {
                                if v <= av {
                                    continue;
                                }
                            }
                            if track_scores {
                                record_score(&mut max_score, score)?;
                            }
                            if has_bar && (v > bar_val || (v == bar_val && pos >= bar_pos)) {
                                continue;
                            }
                            kept.push((v, pos));
                            if kept.len() >= 2 * want.max(16) {
                                kept.select_nth_unstable_by(want - 1, cmp_asc);
                                kept.truncate(want);
                                let worst = *kept.iter().max_by(|a, b| cmp_asc(a, b)).unwrap();
                                bar_val = worst.0;
                                bar_pos = worst.1;
                                has_bar = true;
                            }
                        }
                        if kept.len() > want {
                            kept.select_nth_unstable_by(want - 1, cmp_asc);
                            kept.truncate(want);
                        }
                        if skip > 0 {
                            if skip >= kept.len() {
                                return Some(Selected { positions: Vec::new(), count: cand.len(), max_score });
                            }
                            kept.select_nth_unstable_by(skip, cmp_asc);
                            let page = &mut kept[skip..];
                            page.sort_unstable_by(cmp_asc);
                            return Some(Selected {
                                positions: page.iter().map(|e| e.1).collect(),
                                count: cand.len(),
                                max_score,
                            });
                        }
                        kept.sort_unstable_by(cmp_asc);
                        return Some(Selected {
                            positions: kept.into_iter().map(|e| e.1).collect(),
                            count: cand.len(),
                            max_score,
                        });
                    } else {
                        let cmp_desc = |a: &(i64, usize), b: &(i64, usize)| b.0.cmp(&a.0).then_with(|| a.1.cmp(&b.1));
                        for &SortCandidate { position: pos, doc, score } in cand {
                            let v = *flat.get(doc as usize)?;
                            if let Some(av) = after_v {
                                if v >= av {
                                    continue;
                                }
                            }
                            if track_scores {
                                record_score(&mut max_score, score)?;
                            }
                            if has_bar && (v < bar_val || (v == bar_val && pos >= bar_pos)) {
                                continue;
                            }
                            kept.push((v, pos));
                            if kept.len() >= 2 * want.max(16) {
                                kept.select_nth_unstable_by(want - 1, cmp_desc);
                                kept.truncate(want);
                                let worst = *kept.iter().max_by(|a, b| cmp_desc(a, b)).unwrap();
                                bar_val = worst.0;
                                bar_pos = worst.1;
                                has_bar = true;
                            }
                        }
                        if kept.len() > want {
                            kept.select_nth_unstable_by(want - 1, cmp_desc);
                            kept.truncate(want);
                        }
                        if skip > 0 {
                            if skip >= kept.len() {
                                return Some(Selected { positions: Vec::new(), count: cand.len(), max_score });
                            }
                            kept.select_nth_unstable_by(skip, cmp_desc);
                            let page = &mut kept[skip..];
                            page.sort_unstable_by(cmp_desc);
                            return Some(Selected {
                                positions: page.iter().map(|e| e.1).collect(),
                                count: cand.len(),
                                max_score,
                            });
                        }
                        kept.sort_unstable_by(cmp_desc);
                        return Some(Selected {
                            positions: kept.into_iter().map(|e| e.1).collect(),
                            count: cand.len(),
                            max_score,
                        });
                    }
                }
            }
        }
    }

    // `general sort` order: per spec, integer cells by value, others with
    // `cmp_sort_cells`; descending reverses the order of present values.
    // Each candidate's cells are checked before comparison, so keys can
    // stay in the columns and the candidate only needs its two positions.
    let cmp = |&(a_pos, a_doc): &(usize, usize), &(b_pos, b_doc): &(usize, usize)| {
        for (sp, col) in specs.iter().zip(&cols) {
            let (c, present) = match col {
                None => (a_pos.cmp(&b_pos), true),
                Some(col) => {
                    let x = col.cells[a_doc].as_ref().unwrap();
                    let y = col.cells[b_doc].as_ref().unwrap();
                    let c = match (x.int, y.int) {
                        (Some(p), Some(q)) if x.cell.0 == y.cell.0 => p.cmp(&q),
                        _ => cmp_sort_cells(&x.cell, &y.cell),
                    };
                    (c, !x.cell.0 && !y.cell.0)
                }
            };
            let c = if sp.desc && present { c.reverse() } else { c };
            if c != Ordering::Equal {
                return c;
            }
        }
        a_pos.cmp(&b_pos)
    };
    // search_after: the hit's values compared with the after values as
    // `sort_after_gt` does (integers as i128, the rest compare_sort_values)
    let after: Option<Vec<(Value, Option<i128>)>> = match after {
        Some(a) => {
            if a.len() != specs.len() {
                return None;
            }
            Some(
                a.iter()
                    .zip(specs)
                    .map(|(v, sp)| {
                        let v = sort_after_value(v, sp).unwrap_or(Value::Null);
                        let i = int_key(&v);
                        (v, i)
                    })
                    .collect(),
            )
        }
        None => None,
    };
    let after_ok = |pos: usize, doc: usize| -> bool {
        let Some(after) = &after else { return true };
        for ((sp, col), (b, bi)) in specs.iter().zip(&cols).zip(after) {
            let c = match col {
                None => match bi {
                    Some(q) => (pos as i128).cmp(q),
                    None => compare_sort_values(&serde_json::json!(pos as i64), b),
                },
                Some(col) => {
                    let x = col.cells[doc].as_ref().unwrap();
                    match (x.int, bi) {
                        (Some(p), Some(q)) => p.cmp(q),
                        _ => compare_sort_values(&x.cell.1, b),
                    }
                }
            };
            let c = if sp.desc { c.reverse() } else { c };
            match c {
                Ordering::Greater => return true,
                Ordering::Less => return false,
                Ordering::Equal => {}
            }
        }
        false
    };
    let mut kept = Vec::new();
    // the worst kept key once `kept` was cut to `want`: later candidates must beat it
    let mut bar = None;
    for &SortCandidate { position: pos, doc, score } in cand {
        let doc = doc as usize;
        if cols.iter().flatten().any(|col| col.cells.get(doc).and_then(Option::as_ref).is_none()) {
            return None;
        }
        if want == 0 || !after_ok(pos, doc) {
            continue;
        }
        if track_scores {
            record_score(&mut max_score, score)?;
        }
        let item = (pos, doc);
        if let Some(b) = &bar {
            if cmp(&item, b) != Ordering::Less {
                continue;
            }
        }
        kept.push(item);
        if kept.len() >= 2 * want.max(16) {
            kept.select_nth_unstable_by(want - 1, cmp);
            kept.truncate(want);
            bar = kept.iter().copied().max_by(cmp);
        }
    }
    if kept.len() > want && want > 0 {
        kept.select_nth_unstable_by(want - 1, cmp);
        kept.truncate(want);
    }
    if skip > 0 {
        if skip >= kept.len() {
            return Some(Selected { positions: Vec::new(), count: cand.len(), max_score });
        }
        kept.select_nth_unstable_by(skip, cmp);
        let page = &mut kept[skip..];
        page.sort_by(cmp);
        return Some(Selected {
            positions: page.iter().map(|e| e.0).collect(),
            count: cand.len(),
            max_score,
        });
    }
    kept.sort_by(cmp);
    kept.truncate(want);
    Some(Selected { positions: kept.into_iter().map(|e| e.0).collect(), count: cand.len(), max_score })
}
