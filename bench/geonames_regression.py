#!/usr/bin/env python3
"""Run both Geonames regression profiles and optionally check an earlier run's digests."""

import argparse
import datetime as dt
import json
from pathlib import Path

import osb
import scorecard
from geonames_checks import PROBES

PROFILES = {
    "120k": (120_000, "1", []),
    "1m": (1_000_000, "8.7", ["--include-tasks", "term,phrase,scroll,large_terms,large_filtered_terms,"
                              "country_agg_uncached,field_value_script_score", "--params", "iterations=5"]),
}


def summarize(path: Path, target: str) -> dict:
    raw = json.loads((path / f"osb-geonames-{target}.json").read_text())
    tasks = raw["tasks"]
    bulk = tasks["index-append"]
    probes = raw.get("response_probes", {})
    setup, _ = osb.split_setup(list(tasks))
    errors = []
    for name, task in tasks.items():
        status = task["status"]
        if status != "ok" and (status != "no_metrics" or name not in setup):
            errors.append(f"{name}: {status}")
        elif (task.get("osb") or {}).get("error_rate"):
            errors.append(f"{name}: nonzero error rate")
    errors.extend(f"{name}: {probes.get(name, {}).get('error', 'missing response digest')}" for name in PROBES
                  if not probes.get(name, {}).get("sha256"))
    if raw.get("oom_kills") or raw.get("died"):
        errors.append("benchmark container exited or reported an OOM kill")
    return {"documents": raw["verified_documents"], "errors": errors, "response_probes": probes,
            "bulk_docs_s": bulk["osb"]["throughput"]["median"],
            "bulk_peak_bytes": (bulk.get("resources") or {}).get("mem_peak"),
            "query_peak_bytes": (raw.get("query_resources") or {}).get("mem_peak"),
            "peak_bytes": (raw.get("resources_total") or {}).get("mem_peak")}


def digest_errors(profile: str, target: str, current: dict, baseline: dict) -> list[str]:
    if current["documents"] != baseline["documents"]:
        return [f"{profile}/{target}: baseline uses a different document count"]
    errors = []
    for name, probe in current["response_probes"].items():
        expected = baseline["response_probes"].get(name, {})
        expected_digest = expected.get("sha256")
        if probe.get("hit_id_basis") and not expected.get("hit_id_basis") and expected_digest:
            if probe.get("raw_sha256") != expected_digest:
                errors.append(f"{profile}/{target}/{name}: refresh the baseline to compare hits by GeoNames ID")
            continue
        if not expected_digest or probe.get("sha256") != expected_digest:
            errors.append(f"{profile}/{target}/{name}: response digest differs from baseline")
    return errors


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path)
    parser.add_argument("--targets", default="ref,go,rust")
    parser.add_argument("--cpus", default="4")
    parser.add_argument("--memory", default="24g")
    parser.add_argument("--heap", default="12g")
    parser.add_argument("--cpuset-cpus")
    parser.add_argument("--baseline", type=Path, help="previous regression output directory to check")
    parser.add_argument("--offline", action="store_true")
    parser.add_argument("--no-build", action="store_true")
    args = parser.parse_args()
    out = args.out or osb.BENCH / "results" / dt.datetime.now().strftime("geonames-regression-%Y%m%d-%H%M%S")
    baseline = json.loads((args.baseline / "regression.json").read_text()) if args.baseline else None
    out.mkdir(parents=True, exist_ok=False)
    common = ["--workload", "geonames", "--preset", "sample", "--targets", args.targets, "--cpus", args.cpus,
              "--memory", args.memory, "--heap", args.heap, "--chunk", "12", "--task-timeout", "220",
              "--drain-timeout", "30", "--latency-percentiles", "50,90,95,99,100"]
    for name, warmups, iterations in [("term", 2, 100), ("phrase", 2, 100), ("scroll", 1, 3),
                                      ("large_terms", 1, 2), ("large_filtered_terms", 1, 2),
                                      ("large_prohibited_terms", 1, 2)]:
        common += ["--params", f"{name}_warmup_iterations={warmups}", "--params", f"{name}_iterations={iterations}"]
    if args.cpuset_cpus:
        common += ["--cpuset-cpus", args.cpuset_cpus]
    if args.offline:
        common += ["--offline"]
    if args.no_build:
        common += ["--no-build"]
    summary, errors = {}, []
    for profile, (documents, share, extra) in PROFILES.items():
        path = out / profile
        osb.main(common + ["--out", str(path), "--verify-geonames", str(documents),
                           "--params", f"ingest_percentage={share}"] + extra)
        scorecard.build(path)
        summary[profile] = {}
        for target in args.targets.split(","):
            result = summarize(path, target)
            summary[profile][target] = result
            errors.extend(f"{profile}/{target}/{error}" for error in result["errors"])
            if baseline is not None:
                expected = baseline.get(profile, {}).get(target)
                if expected is None:
                    errors.append(f"{profile}/{target}: missing baseline")
                else:
                    errors.extend(digest_errors(profile, target, result, expected))
        if "--no-build" not in common:
            common += ["--no-build"]
    (out / "regression.json").write_text(json.dumps(summary, indent=2) + "\n")
    print(f"regression results: {out}", flush=True)
    if errors:
        for error in errors:
            print(error, flush=True)
        raise SystemExit(1)


if __name__ == "__main__":
    main()
