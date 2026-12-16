use std::path::Path;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Mutex, OnceLock};
use std::time::{Duration, Instant};

use axum::response::Response;
use serde_json::json;

use crate::errors::{err_response, ApiError};

static BREAKER: OnceLock<MemoryBreaker> = OnceLock::new();

struct MemoryBreaker {
    limit: u64,
    sample: Mutex<(Instant, u64)>,
    tripped: AtomicU64,
}

pub(crate) fn configure() -> Result<(), String> {
    let raw = std::env::var("SLOP_MEMORY_LIMIT").unwrap_or_default();
    let budget = parse_limit(&raw)?.unwrap_or_else(detect_budget);
    if budget > 0 {
        let _ = BREAKER.set(MemoryBreaker {
            limit: budget - budget.div_ceil(20),
            sample: Mutex::new((Instant::now(), memory_used())),
            tripped: AtomicU64::new(0),
        });
    }
    Ok(())
}

fn parse_limit(raw: &str) -> Result<Option<u64>, String> {
    let value = raw.trim().to_ascii_lowercase();
    if value.is_empty() {
        return Ok(None);
    }
    if matches!(value.as_str(), "off" | "none" | "false" | "disabled") {
        return Ok(Some(0));
    }
    let number_len = value.bytes().take_while(u8::is_ascii_digit).count();
    let (number, unit) = value.split_at(number_len);
    let scale = match unit.trim() {
        "" | "b" => 1,
        "k" | "kb" | "ki" | "kib" => 1 << 10,
        "m" | "mb" | "mi" | "mib" => 1 << 20,
        "g" | "gb" | "gi" | "gib" => 1 << 30,
        "t" | "tb" | "ti" | "tib" => 1 << 40,
        _ => return Err(format!("invalid SLOP_MEMORY_LIMIT [{raw}]")),
    };
    number
        .parse::<u64>()
        .ok()
        .and_then(|n| n.checked_mul(scale))
        .filter(|&n| n < (1 << 60))
        .map(Some)
        .ok_or_else(|| format!("invalid SLOP_MEMORY_LIMIT [{raw}]"))
}

fn detect_budget() -> u64 {
    let cgroup_v2 = Path::new("/sys/fs/cgroup");
    let process_cgroup = std::fs::read_to_string("/proc/self/cgroup").unwrap_or_default();
    let level = process_cgroup
        .lines()
        .find_map(|line| line.strip_prefix("0::/"));
    let mut budget = proc_kib("/proc/meminfo", "MemTotal:").unwrap_or(u64::MAX);
    let mut constrain = |path: &Path| {
        if let Some(limit) = std::fs::read_to_string(path)
            .ok()
            .and_then(|text| text.trim().parse::<u64>().ok())
            .filter(|&n| n > 0 && n < (1 << 60))
        {
            budget = budget.min(limit);
        }
    };
    if let Some(level) = level {
        for ancestor in Path::new(level).ancestors() {
            constrain(&cgroup_v2.join(ancestor).join("memory.max"));
        }
    }
    constrain(&cgroup_v2.join("memory.max"));
    constrain(&cgroup_v2.join("memory/memory.limit_in_bytes"));
    if budget == u64::MAX {
        0
    } else {
        budget
    }
}

fn proc_kib(path: &str, key: &str) -> Option<u64> {
    let text = std::fs::read_to_string(path).ok()?;
    let line = text.lines().find_map(|line| line.strip_prefix(key))?;
    line.split_whitespace()
        .next()?
        .parse::<u64>()
        .ok()?
        .checked_mul(1024)
}

fn memory_used() -> u64 {
    proc_kib("/proc/self/status", "VmRSS:").unwrap_or(0)
}

impl MemoryBreaker {
    fn usage(&self, fresh: bool) -> u64 {
        let mut sample = self.sample.lock().unwrap_or_else(|err| err.into_inner());
        if fresh || sample.0.elapsed() >= Duration::from_millis(50) {
            *sample = (Instant::now(), memory_used());
        }
        sample.1
    }
}

fn exempt(method: &str, path: &str) -> bool {
    let mut segments = path.trim_matches('/').split('/');
    let first = segments.next().unwrap_or_default();
    if first.is_empty() || matches!(method, "HEAD" | "DELETE" | "OPTIONS") {
        return true;
    }
    if matches!(first, "_cluster" | "_nodes" | "_cat" | "_tasks") {
        return true;
    }
    let endpoint = segments.next().unwrap_or(first);
    if matches!(
        endpoint,
        "_delete_by_query" | "_flush" | "_refresh" | "_close" | "_cache"
    ) {
        return true;
    }
    method == "GET"
        && !matches!(
            endpoint,
            "_search" | "_msearch" | "_count" | "_explain" | "_mget"
        )
}

pub(super) fn check(method: &str, path: &str, estimate: u64) -> Option<Response> {
    let breaker = BREAKER.get()?;
    if exempt(method, path)
        || breaker.usage(estimate >= 64 << 10).saturating_add(estimate) < breaker.limit
    {
        return None;
    }
    let wanted = breaker.usage(true).saturating_add(estimate);
    if wanted < breaker.limit {
        return None;
    }
    breaker.tripped.fetch_add(1, Ordering::Relaxed);
    let size = |bytes: u64| super::node_stats::human_size(i64::try_from(bytes).unwrap_or(i64::MAX));
    let reason = format!(
        "[parent] Data too large, data for [<http_request>] would be [{wanted}/{}], which is larger than the limit of [{}/{}]",
        size(wanted), breaker.limit, size(breaker.limit)
    );
    let error = ApiError::new("circuit_breaking_exception", &reason, 429)
        .field("bytes_wanted", json!(wanted))
        .field("bytes_limit", json!(breaker.limit))
        .field("durability", json!("PERMANENT"));
    let mut response = err_response(error);
    response.headers_mut().insert(
        "x-opensearch-version",
        axum::http::HeaderValue::from_static("OpenSearch/3.9.0 (opensearch)"),
    );
    Some(response)
}

pub(super) fn stats() -> Option<(u64, u64, u64)> {
    let breaker = BREAKER.get()?;
    Some((
        breaker.limit,
        breaker.usage(false),
        breaker.tripped.load(Ordering::Relaxed),
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_limits_and_rejects_overflow() {
        assert_eq!(parse_limit(" "), Ok(None));
        assert_eq!(parse_limit("Off"), Ok(Some(0)));
        assert_eq!(parse_limit("512 MiB"), Ok(Some(512 << 20)));
        assert_eq!(parse_limit("100"), Ok(Some(100)));
        assert!(parse_limit("99999999999tb").is_err());
        assert!(parse_limit("-1").is_err());
    }

    #[test]
    fn admits_inspection_and_cleanup_under_pressure() {
        assert!(exempt("GET", "/_nodes/stats/breaker"));
        assert!(exempt("DELETE", "/example"));
        assert!(!exempt("GET", "/example/_search"));
        assert!(!exempt("POST", "/_bulk"));
    }
}
