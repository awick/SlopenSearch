#!/usr/bin/env python3
"""Scale benchmarks for k-NN (HNSW recall/latency/RSS) and percentiles (t-digest & HDR)."""

import argparse
import json
import math
import os
import random
import socket
import subprocess
import time

import httpx


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def rss_mib(pid):
    try:
        with open(f"/proc/{pid}/status") as f:
            for line in f:
                if line.startswith("VmRSS:"):
                    return int(line.split()[1]) / 1024.0
    except OSError:
        pass
    return 0.0


def start_server(binary, extra_env=None):
    port = free_port()
    env = {"HOST": "127.0.0.1", "PORT": str(port), "SLOP_IN_MEMORY": "true"}
    if extra_env:
        env.update(extra_env)
    proc = subprocess.Popen([binary], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    url = f"http://127.0.0.1:{port}"
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        try:
            if httpx.get(url, timeout=0.5).status_code == 200:
                return proc, url
        except Exception:
            time.sleep(0.05)
    proc.terminate()
    raise RuntimeError(f"server {binary} failed to start")


def bench_knn(binary, label, n_docs=10000, dim=64, n_queries=40, k=10):
    rng = random.Random(42)
    vectors = [[rng.gauss(0.0, 1.0) for _ in range(dim)] for _ in range(n_docs)]
    queries = [[rng.gauss(0.0, 1.0) for _ in range(dim)] for _ in range(n_queries)]

    # Exact L2 top-k ground truth
    gt = []
    for q in queries:
        dists = []
        for idx, v in enumerate(vectors):
            d = sum((a - b) * (a - b) for a, b in zip(q, v))
            dists.append((d, str(idx)))
        dists.sort()
        gt.append({doc_id for _, doc_id in dists[:k]})

    proc, url = start_server(binary)
    try:
        c = httpx.Client(base_url=url, timeout=60.0)
        r = c.put("/vecs", json={
            "settings": {"index": {"knn": True, "number_of_shards": 1, "number_of_replicas": 0}},
            "mappings": {"properties": {
                "vec": {"type": "knn_vector", "dimension": dim, "space_type": "l2",
                        "method": {"name": "hnsw", "space_type": "l2", "engine": "faiss",
                                   "parameters": {"ef_construction": 128, "m": 16}}},
                "grp": {"type": "keyword"},
            }},
        })
        assert r.status_code == 200, r.text

        t0 = time.perf_counter()
        batch = 1000
        for b in range(0, n_docs, batch):
            lines = []
            for i in range(b, min(b + batch, n_docs)):
                lines.append(json.dumps({"index": {"_index": "vecs", "_id": str(i)}}))
                lines.append(json.dumps({"vec": vectors[i], "grp": f"g{i % 5}"}))
            r = c.post("/vecs/_bulk?refresh=true", content="\n".join(lines) + "\n",
                       headers={"Content-Type": "application/x-ndjson"})
            assert r.status_code == 200 and not r.json()["errors"], r.text[:200]
        index_s = time.perf_counter() - t0
        rss_after_index = rss_mib(proc.pid)

        # Warmup
        c.post("/vecs/_search", json={"size": k, "query": {"knn": {"vec": {"vector": queries[0], "k": k}}}})
        rss_after_query = rss_mib(proc.pid)

        lats = []
        recalls = []
        for q, truth in zip(queries, gt):
            t0 = time.perf_counter()
            r = c.post("/vecs/_search", json={"size": k, "query": {"knn": {"vec": {"vector": q, "k": k}}}})
            lats.append((time.perf_counter() - t0) * 1000.0)
            assert r.status_code == 200, r.text
            got = {h["_id"] for h in r.json()["hits"]["hits"]}
            recalls.append(len(got & truth) / k)

        filt_lats = []
        for q in queries[:20]:
            t0 = time.perf_counter()
            r = c.post("/vecs/_search", json={
                "size": k,
                "query": {"knn": {"vec": {"vector": q, "k": k, "filter": {"term": {"grp": "g0"}}}}},
            })
            filt_lats.append((time.perf_counter() - t0) * 1000.0)
            assert r.status_code == 200, r.text

        lats.sort()
        filt_lats.sort()
        return {
            "engine": label,
            "docs": n_docs,
            "dim": dim,
            "docs_per_s": round(n_docs / index_s, 1),
            "recall_at_10": round(sum(recalls) / len(recalls), 4),
            "p50_ms": round(lats[len(lats) // 2], 2),
            "p95_ms": round(lats[int(len(lats) * 0.95)], 2),
            "filtered_p50_ms": round(filt_lats[len(filt_lats) // 2], 2),
            "rss_index_mib": round(rss_after_index, 1),
            "rss_query_mib": round(rss_after_query, 1),
        }
    finally:
        proc.terminate()
        proc.wait()


def exact_quantile(sorted_vals, p):
    idx = (p / 100.0) * (len(sorted_vals) - 1)
    lo = int(math.floor(idx))
    hi = min(len(sorted_vals) - 1, lo + 1)
    frac = idx - lo
    return sorted_vals[lo] * (1.0 - frac) + sorted_vals[hi] * frac


def bench_percentiles(binary, label, n_docs=40000):
    rng = random.Random(123)
    uniform = [rng.uniform(0.0, 100000.0) for _ in range(n_docs)]
    skewed = [min(1e7, 10.0 / (max(1e-6, rng.random()) ** 1.2)) for _ in range(n_docs)]
    bimodal = [rng.gauss(10.0, 2.0) if rng.random() < 0.95 else rng.gauss(100000.0, 500.0) for _ in range(n_docs)]
    bimodal = [max(0.0, v) for v in bimodal]

    truth = {}
    percs = [50.0, 95.0, 99.0, 99.9]
    for name, arr in [("uniform", uniform), ("skewed", skewed), ("bimodal", bimodal)]:
        s = sorted(arr)
        truth[name] = {p: exact_quantile(s, p) for p in percs}

    proc, url = start_server(binary)
    try:
        c = httpx.Client(base_url=url, timeout=60.0)
        r = c.put("/metrics", json={
            "settings": {"index": {"number_of_shards": 5, "number_of_replicas": 0}},
            "mappings": {"properties": {
                "uniform": {"type": "double"},
                "skewed": {"type": "double"},
                "bimodal": {"type": "double"},
            }},
        })
        assert r.status_code == 200, r.text
        for b in range(0, n_docs, 2000):
            lines = []
            for i in range(b, min(b + 2000, n_docs)):
                lines.append(json.dumps({"index": {"_index": "metrics", "_id": str(i)}}))
                lines.append(json.dumps({"uniform": uniform[i], "skewed": skewed[i], "bimodal": bimodal[i]}))
            r = c.post("/metrics/_bulk?refresh=true", content="\n".join(lines) + "\n",
                       headers={"Content-Type": "application/x-ndjson"})
            assert r.status_code == 200 and not r.json()["errors"], r.text[:200]

        results = {}
        for mode in ("tdigest", "hdr"):
            mode_res = {}
            for field in ("uniform", "skewed", "bimodal"):
                agg = {"field": field, "percents": percs}
                if mode == "hdr":
                    agg["hdr"] = {"number_of_significant_value_digits": 3}
                else:
                    agg["tdigest"] = {"compression": 100}
                body = {"size": 0, "aggs": {"p": {"percentiles": agg}}}
                # warmup
                r = c.post("/metrics/_search", json=body)
                assert r.status_code == 200, r.text
                lats = []
                for _ in range(5):
                    t0 = time.perf_counter()
                    r = c.post("/metrics/_search", json=body)
                    lats.append((time.perf_counter() - t0) * 1000.0)
                vals = r.json()["aggregations"]["p"]["values"]
                max_rel_err = 0.0
                for p in percs:
                    got = vals[str(p)]
                    exp = truth[field][p]
                    rel = abs(got - exp) / max(1.0, abs(exp))
                    max_rel_err = max(max_rel_err, rel)
                lats.sort()
                mode_res[field] = {
                    "p50_ms": round(lats[2], 2),
                    "max_rel_err_pct": round(max_rel_err * 100.0, 3),
                }
            results[mode] = mode_res
        return {"engine": label, "docs": n_docs, "shards": 5, "results": results}
    finally:
        proc.terminate()
        proc.wait()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--go", default="/tmp/slopensearch-go")
    parser.add_argument("--rust", default="servers/rust/target/release/slopensearch")
    args = parser.parse_args()

    out = {"knn": [], "percentiles": []}
    for label, binary in [("go", args.go), ("rust", args.rust)]:
        out["knn"].append(bench_knn(binary, label))
        out["percentiles"].append(bench_percentiles(binary, label))
    print(json.dumps(out, indent=2))


if __name__ == "__main__":
    main()
