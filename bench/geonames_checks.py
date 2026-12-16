"""Fixed Geonames requests for comparing responses across builds of one engine."""

import hashlib
import json
import statistics
import time

from loadgen import Conn

TERM = {"term": {"country_code.raw": "AD"}}
PAGE = {"size": 10, "sort": [{"geonameid": "asc"}], "track_total_hits": True}
WARMUPS = 2
SAMPLES = 20
PROBES = {
    "term": {**PAGE, "query": TERM},
    "phrase": {**PAGE, "query": {"match_phrase": {"name": "Pic de Font Blanca"}}},
    "country_metrics": {
        "size": 0,
        "aggs": {"countries": {
            "terms": {"field": "country_code.raw", "order": [{"maximum": "desc"}, {"_key": "asc"}]},
            "aggs": {
                "total": {"sum": {"field": "population"}},
                "minimum": {"min": {"field": "population"}},
                "maximum": {"max": {"field": "population"}},
                "mean": {"avg": {"field": "population"}},
            },
        }},
    },
    "field_script": {**PAGE, "sort": [{"_score": "desc"}, {"geonameid": "asc"}], "query": {"script_score": {
        "query": TERM,
        "script": {"source": "1.0 + doc['population'].value"},
    }}},
}


def response_digest(response: dict, *, stable_ids: bool = False) -> str:
    payload = {k: v for k, v in response.items() if k not in ("took", "_scroll_id")}
    hits = payload.get("hits")
    if stable_ids and hits and hits["hits"]:
        normalized = []
        for hit in hits["hits"]:
            if "geonameid" not in hit.get("_source", {}):
                raise ValueError("GeoNames hit is missing its corpus identifier")
            # The corpus identity remains in _source and the sort values.
            normalized.append({k: v for k, v in hit.items() if k != "_id"})
        payload["hits"] = {**hits, "hits": normalized}
    encoded = json.dumps(payload, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode()
    return hashlib.sha256(encoded).hexdigest()


def measure_probes(port: int, timeout: float, sampler) -> dict:
    conn = Conn(port, timeout=timeout)
    result = {}
    for name, body in PROBES.items():
        encoded = json.dumps(body).encode()
        try:
            check = None
            samples = []
            for i in range(WARMUPS + SAMPLES):
                if i == WARMUPS:
                    window_start = time.time()
                start = time.perf_counter()
                status, raw = conn.req("POST", "/geonames/_search?request_cache=false", encoded)
                elapsed = (time.perf_counter() - start) * 1000
                if status != 200:
                    raise RuntimeError(f"HTTP {status}: {raw[:500].decode(errors='replace')}")
                response = json.loads(raw)
                if response.get("timed_out") or response["_shards"]["failed"]:
                    raise RuntimeError("search timed out or had a shard failure")
                if name == "country_metrics":
                    matches = response["aggregations"]["countries"]["buckets"]
                else:
                    matches = response["hits"]["hits"]
                if not matches:
                    raise RuntimeError("fixed probe returned no matches")
                digest = response_digest(response)
                if check is None:
                    check = digest
                elif check != digest:
                    raise RuntimeError(f"response changed within the run ({check} != {digest})")
                if i >= WARMUPS:
                    samples.append(elapsed)
            resources = sampler.window(window_start, time.time())
            result[name] = {"samples": len(samples), "p50_ms": statistics.median(samples),
                            "p95_ms": statistics.quantiles(samples, n=20, method="inclusive")[-1],
                            "peak_bytes": resources.get("mem_peak"), "returned": len(matches), "sha256": check}
            if name != "country_metrics":
                result[name].update(sha256=response_digest(response, stable_ids=True),
                                    raw_sha256=check, hit_id_basis="geonameid")
        except (KeyError, ValueError, RuntimeError) as exc:
            result[name] = {"error": str(exc)}
        print(f"    probe {name}: {result[name]}", flush=True)
    if conn.c:
        conn.c.close()
    return result
