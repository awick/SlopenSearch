//! Scroll continuation pages (see `search::handle_scroll`).
//!
//! A page is the search of the scroll's point-in-time view with `from` = the
//! scroll position and `size` = the page size. Instead of searching once per
//! page, a continuation searches a *window* of several pages and keeps it in
//! the scroll context; the following pages are cut from it. Apart from the
//! hits, a search response does not depend on `from`/`size` (`hits.max_score`
//! is the maximum over every hit, as in OpenSearch).

use serde_json::{json, Map, Value};
use std::cell::Cell;

use crate::model::Index;
use crate::search::source::{filter_source, mapping_source_spec, source_enabled_search};

/// A constant-score match-all search can read its immutable snapshot in order.
#[derive(Clone)]
pub struct LinearScroll {
    score: Value,
    total: usize,
    shards: Value,
    omit_source: bool,
    source_filter: Option<Value>,
    sort_doc: bool,
}

impl LinearScroll {
    pub fn prepare(
        idx: &Index,
        body: &Value,
        req: &crate::http::Req,
        first: &Value,
    ) -> Option<Self> {
        let body = body.as_object()?;
        if !body
            .keys()
            .all(|key| matches!(key.as_str(), "query" | "size" | "_source" | "sort"))
            || !req
                .query
                .iter()
                .all(|(key, _)| matches!(key.as_str(), "scroll" | "size"))
            || idx.searcher.has_stale_documents()
        {
            return None;
        }
        let sort_doc = match body.get("sort") {
            None => false,
            Some(Value::String(field)) if field == "_doc" => true,
            Some(Value::Array(fields))
                if fields.len() == 1 && fields[0].as_str() == Some("_doc") =>
            {
                true
            }
            _ => return None,
        };
        let source = match body.get("_source") {
            None => true,
            Some(Value::Bool(value)) => *value,
            _ => return None,
        };
        let empty_query = Map::new();
        let query = match body.get("query") {
            Some(query) => query.as_object()?,
            None => &empty_query,
        };
        let score = crate::search::index::match_all_page_score(idx, query)?;
        let score = if sort_doc {
            Value::Null
        } else {
            crate::search::javanum::score_value(crate::mapping::knn::f32r(score))
        };
        Some(Self {
            score,
            total: idx.order.len(),
            shards: first.get("_shards")?.clone(),
            omit_source: !source || !source_enabled_search(idx),
            source_filter: mapping_source_spec(idx),
            sort_doc,
        })
    }

    /// Fast path that writes a scroll page directly to JSON bytes without cloning
    /// document Values or constructing intermediate serde_json::Map hit objects.
    pub fn page_bytes(
        &self,
        idx: &Index,
        scroll_id: &str,
        pos: usize,
        size: usize,
    ) -> Option<(usize, Vec<u8>)> {
        if self.source_filter.is_some()
            || !idx.doc_ignored.is_empty()
            || !idx.routing.is_empty()
        {
            return None;
        }
        use std::io::Write;
        let end = (pos + size).min(idx.order.len());
        let count = end.saturating_sub(pos);
        let mut buf = Vec::with_capacity(count.saturating_mul(256) + 256);
        let _ = write!(buf, "{{\"_scroll_id\":");
        serde_json::to_writer(&mut buf, scroll_id).ok()?;
        let _ = write!(buf, ",\"took\":1,\"timed_out\":false,\"_shards\":");
        serde_json::to_writer(&mut buf, &self.shards).ok()?;
        let _ = write!(
            buf,
            ",\"hits\":{{\"total\":{{\"value\":{},\"relation\":\"eq\"}},\"max_score\":",
            self.total
        );
        if self.total == 0 {
            buf.extend_from_slice(b"null");
        } else {
            serde_json::to_writer(&mut buf, &self.score).ok()?;
        }
        buf.extend_from_slice(b",\"hits\":[");
        let idx_name_json = serde_json::to_string(&idx.name).ok()?;
        let score_json = serde_json::to_string(&self.score).ok()?;
        let mut written = 0usize;
        for (ordinal, id) in idx.order.iter().enumerate().skip(pos).take(size) {
            let doc = idx.docs.get(id)?;
            if written > 0 {
                buf.push(b',');
            }
            buf.extend_from_slice(b"{\"_index\":");
            buf.extend_from_slice(idx_name_json.as_bytes());
            buf.extend_from_slice(b",\"_id\":");
            serde_json::to_writer(&mut buf, id).ok()?;
            buf.extend_from_slice(b",\"_score\":");
            buf.extend_from_slice(score_json.as_bytes());
            if !self.omit_source {
                buf.extend_from_slice(b",\"_source\":");
                if let Some(raw) = idx.raw_sources.get(id) {
                    buf.extend_from_slice(raw);
                } else {
                    serde_json::to_writer(&mut buf, doc).ok()?;
                }
            }
            if self.sort_doc {
                let _ = write!(buf, ",\"sort\":[{}]", ordinal);
            }
            buf.push(b'}');
            written += 1;
        }
        buf.extend_from_slice(b"]}}");
        Some((written, buf))
    }

    pub fn page(&self, idx: &Index, pos: usize, size: usize) -> Option<Value> {
        let mut hits = Vec::with_capacity(size.min(self.total.saturating_sub(pos)));
        for (ordinal, id) in idx.order.iter().enumerate().skip(pos).take(size) {
            let doc = idx.docs.get(id)?;
            let mut hit =
                crate::http::search::base_search_hit(idx, &idx.name, id, self.score.clone(), false);
            if let Some(ignored) = idx.doc_ignored.get(id) {
                hit.insert("_ignored".to_string(), json!(ignored));
            }
            if !self.omit_source {
                let source = self
                    .source_filter
                    .as_ref()
                    .map_or_else(|| doc.clone(), |spec| filter_source(doc, spec));
                hit.insert("_source".to_string(), source);
            }
            if self.sort_doc {
                hit.insert("sort".to_string(), json!([ordinal]));
            }
            hits.push(Value::Object(hit));
        }
        let max_score = if self.total == 0 {
            Value::Null
        } else {
            self.score.clone()
        };
        let mut section = Map::with_capacity(3);
        section.insert(
            "total".to_string(),
            json!({"value": self.total, "relation": "eq"}),
        );
        section.insert("max_score".to_string(), max_score);
        section.insert("hits".to_string(), Value::Array(hits));
        let mut response = Map::with_capacity(4);
        response.insert("took".to_string(), json!(1));
        response.insert("timed_out".to_string(), Value::Bool(false));
        response.insert("_shards".to_string(), self.shards.clone());
        response.insert("hits".to_string(), Value::Object(section));
        Some(Value::Object(response))
    }
}

thread_local! {
    static SCROLL_PAGE: Cell<bool> = const { Cell::new(false) };
}

/// Runs `f` as a scroll continuation: the result window limit
/// (`index.max_result_window` for `from + size`) does not apply, only the page
/// size is limited (checked when the scroll started).
pub fn as_scroll_page<R>(f: impl FnOnce() -> R) -> R {
    SCROLL_PAGE.with(|s| s.set(true));
    let r = f();
    SCROLL_PAGE.with(|s| s.set(false));
    r
}

pub fn in_scroll_page() -> bool {
    SCROLL_PAGE.with(|s| s.get())
}

/// How many hits a continuation search fetches for pages of `page` hits.
pub fn window_size(page: usize) -> usize {
    let pages = (4096 / page.max(1)).clamp(4, 64);
    page.saturating_mul(pages)
}

pub fn raw_response(bytes: Vec<u8>) -> axum::response::Response {
    use axum::http::{header, HeaderValue, StatusCode};
    use axum::response::IntoResponse;
    (
        StatusCode::OK,
        [(header::CONTENT_TYPE, HeaderValue::from_static("application/json; charset=UTF-8"))],
        bytes,
    )
        .into_response()
}

pub fn response(id: String, payload: Value) -> axum::response::Response {
    let mut out = match payload {
        Value::Object(out) => out,
        _ => serde_json::Map::new(),
    };
    out.shift_remove("_scroll_id");
    out.shift_insert(0, "_scroll_id".to_string(), Value::String(id));
    crate::errors::json_response(200, Value::Object(out))
}

/// A cached window of hits: the response of the search with `from` = `start`
/// and `size` = `size`.
#[derive(Clone)]
pub struct Window {
    pub start: usize,
    pub size: usize,
    pub resp: Value,
}

impl Window {
    /// The response for the page at `pos` with `page` hits, when the window
    /// covers it (a short window means the hits end inside it). The hits of
    /// the page are moved out: pages are read once, in order.
    pub fn take_page(&mut self, pos: usize, page: usize) -> Option<Value> {
        if pos < self.start {
            return None;
        }
        let off = pos - self.start;
        let len = self.resp.get("hits")?.get("hits")?.as_array()?.len();
        if off + page > len && len >= self.size {
            return None;
        }
        let mut out = serde_json::Map::new();
        for (k, v) in self.resp.as_object_mut()? {
            if k != "hits" {
                out.insert(k.clone(), v.clone());
                continue;
            }
            let mut hm = serde_json::Map::new();
            for (hk, hv) in v.as_object_mut()? {
                if hk == "hits" {
                    let all = hv.as_array_mut()?;
                    let (lo, hi) = (off.min(len), (off + page).min(len));
                    let part: Vec<Value> = all[lo..hi].iter_mut().map(std::mem::take).collect();
                    hm.insert(hk.clone(), Value::Array(part));
                } else {
                    hm.insert(hk.clone(), hv.clone());
                }
            }
            out.insert(k.clone(), Value::Object(hm));
        }
        Some(Value::Object(out))
    }
}

/// Query parameters of the request that started a scroll that apply to every
/// page (the paging ones are the scroll's own).
pub fn carried_params(query: &[(String, String)]) -> Vec<(String, String)> {
    query
        .iter()
        .filter(|(k, _)| {
            !matches!(
                k.as_str(),
                "scroll"
                    | "from"
                    | "size"
                    | "request_cache"
                    | "search_pipeline"
                    | "verbose_pipeline"
                    | "filter_path"
                    | "pretty"
                    | "human"
                    | "error_trace"
            )
        })
        .cloned()
        .collect()
}
