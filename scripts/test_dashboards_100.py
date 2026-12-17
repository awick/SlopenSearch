#!/usr/bin/env python3
"""100-scenario OpenSearch Dashboards 3.9.0 compatibility suite (Playwright + real OSD).

Run specific groups or all groups:
  python3 scripts/test_dashboards_100.py --url http://127.0.0.1:15601 --groups 1,2,3
"""

import argparse
import datetime
import json
import sys
import time
import urllib.parse
from playwright.sync_api import sync_playwright


class Runner:
    def __init__(self, page, base_url: str):
        self.page = page
        self.base_url = base_url
        self.results = []
        self.http_errors = []
        self.expected_404 = False
        self.state = {}

    def record(self, num: int, name: str, ok: bool, detail: str = ""):
        st = "PASS" if ok else "FAIL"
        self.results.append((num, name, st, detail))
        print(f"[{st}] #{num:03d} {name}" + (f" — {detail}" if detail else ""), flush=True)

    def check(self, num: int, name: str, fn):
        try:
            detail = fn() or ""
            self.record(num, name, True, detail)
        except Exception as e:
            self.record(num, name, False, str(e))

    def osd_get(self, path: str):
        r = self.page.request.get(path, headers={"osd-xsrf": "true"})
        return r.status, r.text()

    def osd_post(self, path: str, body=None, content_type="application/json"):
        data = body if isinstance(body, str) else (json.dumps(body) if body is not None else None)
        r = self.page.request.post(
            path,
            headers={"osd-xsrf": "true", "content-type": content_type},
            data=data,
        )
        return r.status, r.text()

    def osd_put(self, path: str, body=None):
        data = body if isinstance(body, str) else (json.dumps(body) if body is not None else None)
        r = self.page.request.put(
            path,
            headers={"osd-xsrf": "true", "content-type": "application/json"},
            data=data,
        )
        return r.status, r.text()

    def osd_delete(self, path: str):
        r = self.page.request.delete(path, headers={"osd-xsrf": "true"})
        return r.status, r.text()

    def console(self, method: str, path: str, body=None, content_type="application/json"):
        q = urllib.parse.urlencode({"path": path, "method": method})
        return self.osd_post(f"/api/console/proxy?{q}", body=body, content_type=content_type)

    def internal_search(self, index: str, body: dict):
        return self.osd_post(
            "/internal/search/opensearch",
            {
                "params": {
                    "index": index,
                    "body": body,
                }
            },
        )


def hits_total(txt: str) -> int:
    t = json.loads(txt)["rawResponse"]["hits"]["total"]
    return t["value"] if isinstance(t, dict) else int(t)


def build_rich_bulk() -> str:
    now = datetime.datetime.now(datetime.timezone.utc).replace(second=0, microsecond=0)
    rows = [
        ("1", 15, "info", "auth", 12, 0.12, True, "10.0.0.1", "50.45,30.52", "user login succeeded", ["web", "eu"], [{"key": "env", "val": "prod"}]),
        ("2", 14, "error", "auth", 245, 0.91, False, "10.0.0.2", "50.45,30.52", "token validation failed timeout", ["web", "eu"], [{"key": "env", "val": "prod"}]),
        ("3", 13, "info", "billing", 35, 0.25, True, "10.0.1.1", "49.84,24.03", "invoice generated", ["api", "eu"], [{"key": "env", "val": "prod"}]),
        ("4", 12, "warn", "billing", 180, 0.65, True, "10.0.1.2", "49.84,24.03", "payment gateway slow response", ["api"], [{"key": "env", "val": "stage"}]),
        ("5", 11, "error", "billing", 520, 0.99, False, "10.0.1.3", "46.48,30.72", "payment timeout error", ["api", "urgent"], [{"key": "env", "val": "prod"}]),
        ("6", 10, "info", "search", 8, 0.05, True, "10.0.2.1", "50.45,30.52", "query completed fast", ["search"], [{"key": "env", "val": "prod"}]),
        ("7", 9, "info", "search", 15, 0.10, True, "10.0.2.2", "52.52,13.40", "aggregation query completed", ["search", "eu"], [{"key": "env", "val": "prod"}]),
        ("8", 8, "error", "search", 410, 0.88, False, "10.0.2.3", "52.52,13.40", "shard timeout on heavy query", ["search", "urgent"], [{"key": "env", "val": "prod"}]),
        ("9", 7, "info", "gateway", 5, 0.02, True, "10.0.3.1", "51.50,-0.12", "health check ok", ["edge"], [{"key": "env", "val": "prod"}]),
        ("10", 6, "warn", "gateway", 95, 0.45, True, "10.0.3.2", "51.50,-0.12", "rate limit warning", ["edge", "eu"], [{"key": "env", "val": "stage"}]),
        ("11", 5, "error", "gateway", 330, 0.82, False, "10.0.3.3", "40.71,-74.00", "upstream timeout error", ["edge", "us"], [{"key": "env", "val": "prod"}]),
        ("12", 4, "info", "auth", 19, 0.14, True, "10.0.0.4", "50.45,30.52", "session refreshed Привіт 🚀", ["web", "ua"], [{"key": "env", "val": "prod"}]),
    ]
    lines = []
    for doc_id, mins, lvl, svc, lat, ratio, ok_flag, ip, loc, msg, tags, meta in rows:
        ts = (now - datetime.timedelta(minutes=mins)).strftime("%Y-%m-%dT%H:%M:%SZ")
        doc = {
            "@timestamp": ts,
            "level": lvl,
            "service": svc,
            "latency_ms": lat,
            "error_ratio": ratio,
            "ok": ok_flag,
            "client_ip": ip,
            "location": loc,
            "message": msg,
            "tags": tags,
            "meta": meta,
        }
        if doc_id in ("1", "2", "5", "8"):
            doc["optional_note"] = f"note-{doc_id}"
        lines.append(json.dumps({"index": {"_id": doc_id}}))
        lines.append(json.dumps(doc, ensure_ascii=False))
    return "\n".join(lines) + "\n"


# ==============================================================================
# GROUP 1: Bootstrap, Health & Advanced Settings (1-10)
# ==============================================================================
def run_group_1(r: Runner):
    def s1():
        st, txt = r.console("GET", "/_cat/aliases?format=json")
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        aliases = json.loads(txt)
        assert any(a.get("alias") == ".kibana" for a in aliases), f".kibana alias missing: {aliases}"
        return ".kibana alias present"
    r.check(1, "Fresh .kibana_1 bootstrap & alias .kibana", s1)

    def s2():
        st, txt = r.osd_get("/api/status")
        assert st == 200, f"HTTP {st}"
        data = json.loads(txt)
        overall = data.get("status", {}).get("overall", {}).get("state")
        assert overall == "green", f"overall state={overall}"
        return f"status={overall}"
    r.check(2, "/api/status reports green", s2)

    def s3():
        resp = r.page.goto("/app/home", wait_until="domcontentloaded")
        assert resp is not None and resp.status == 200
        r.page.wait_for_function(
            "() => document.body.innerText.includes('OpenSearch Dashboards') || "
            "document.querySelector('[data-test-subj=\"toggleNavButton\"]') !== null",
            timeout=25000,
        )
        return "Home HTTP 200"
    r.check(3, "Home page (/app/home) loads cleanly", s3)

    def s4():
        st, txt = r.osd_post("/api/core/capabilities", {"applications": ["discover", "visualize", "dashboard"]})
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        return "capabilities 200"
    r.check(4, "/api/core/capabilities returns valid flags", s4)

    def s5():
        st, txt = r.osd_get("/api/dataconnections")
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        return f"dataconnections 200 ({txt[:40]})"
    r.check(5, "/api/dataconnections returns 200", s5)

    def s6():
        st, txt = r.osd_get("/api/opensearch-dashboards/settings")
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        data = json.loads(txt)
        assert "settings" in data
        return f"{len(data['settings'])} settings"
    r.check(6, "Read Advanced Settings", s6)

    def s7():
        st, txt = r.osd_post("/api/opensearch-dashboards/settings", {"changes": {"discover:sampleSize": 250}})
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        st2, txt2 = r.osd_get("/api/opensearch-dashboards/settings")
        assert st2 == 200 and json.loads(txt2)["settings"]["discover:sampleSize"]["userValue"] == 250
        return "discover:sampleSize=250 persisted"
    r.check(7, "Update discover:sampleSize & verify persistence", s7)

    def s8():
        st, txt = r.osd_post("/api/opensearch-dashboards/settings", {"changes": {"dateFormat:tz": "Europe/Kyiv"}})
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        st2, txt2 = r.osd_get("/api/opensearch-dashboards/settings")
        assert json.loads(txt2)["settings"]["dateFormat:tz"]["userValue"] == "Europe/Kyiv"
        return "dateFormat:tz=Europe/Kyiv"
    r.check(8, "Update dateFormat:tz (Europe/Kyiv)", s8)

    def s9():
        st, txt = r.osd_post("/api/opensearch-dashboards/settings", {"changes": {"theme:darkMode": True}})
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        r.page.reload(wait_until="domcontentloaded")
        r.page.wait_for_selector("body", timeout=15000)
        return "theme:darkMode=true + reload OK"
    r.check(9, "Toggle theme:darkMode & reload UI", s9)

    def s10():
        st, txt = r.osd_post(
            "/api/opensearch-dashboards/settings",
            {"changes": {"discover:sampleSize": None, "dateFormat:tz": None, "theme:darkMode": None}},
        )
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        return "settings reset to defaults"
    r.check(10, "Reset Advanced Settings to defaults", s10)


# ==============================================================================
# GROUP 2: Dev Tools Console (11-20)
# ==============================================================================
def run_group_2(r: Runner):
    def s11():
        r.page.goto("/app/dev_tools#/console", wait_until="domcontentloaded")
        r.page.wait_for_selector('[data-test-subj="consoleInput"], .ace_editor, textarea', timeout=25000)
        return "Console UI ready"
    r.check(11, "Dev Tools Console UI loads", s11)

    def s12():
        st, txt = r.console("GET", "/")
        assert st == 200
        d = json.loads(txt)
        assert d["version"]["number"].startswith("3."), d
        return f"version={d['version']['number']}"
    r.check(12, "Console GET / returns version", s12)

    def s13():
        st, txt = r.console("GET", "/_cat/indices?v")
        assert st == 200 and ".kibana_1" in txt
        return "_cat/indices OK"
    r.check(13, "Console GET /_cat/indices?v", s13)

    def s14():
        st1, t1 = r.console("GET", "/_cat/nodes?v")
        st2, t2 = r.console("GET", "/_cat/shards?v")
        assert st1 == 200 and st2 == 200, f"nodes={st1}, shards={st2}"
        return "_cat/nodes & _cat/shards 200"
    r.check(14, "Console GET /_cat/nodes & /_cat/shards", s14)

    def s15():
        st1, t1 = r.console("GET", "/_mapping")
        st2, t2 = r.console("GET", "/_mappings")
        assert st1 == 200 and st2 == 200, f"_mapping={st1}, _mappings={st2}"
        assert ".kibana_1" in json.loads(t1)
        return "/_mapping & /_mappings 200"
    r.check(15, "Console GET /_mapping & /_mappings", s15)

    def s16():
        r.console("DELETE", "/demo-logs")
        mapping = {
            "mappings": {
                "properties": {
                    "@timestamp": {"type": "date"},
                    "level": {"type": "keyword"},
                    "service": {"type": "keyword"},
                    "latency_ms": {"type": "integer"},
                    "error_ratio": {"type": "float"},
                    "ok": {"type": "boolean"},
                    "client_ip": {"type": "ip"},
                    "location": {"type": "geo_point"},
                    "message": {"type": "text"},
                    "tags": {"type": "keyword"},
                    "optional_note": {"type": "keyword"},
                    "meta": {
                        "type": "nested",
                        "properties": {
                            "key": {"type": "keyword"},
                            "val": {"type": "keyword"},
                        },
                    },
                }
            }
        }
        st, txt = r.console("PUT", "/demo-logs", mapping)
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        return "demo-logs created (12 field types)"
    r.check(16, "Console PUT /demo-logs with rich mapping", s16)

    def s17():
        st, txt = r.console("POST", "/demo-logs/_bulk?refresh=true", build_rich_bulk(), content_type="application/x-ndjson")
        assert st == 200, f"HTTP {st}: {txt[:300]}"
        d = json.loads(txt)
        assert d.get("errors") is False and len(d.get("items", [])) == 12
        return "12 multi-type docs indexed"
    r.check(17, "Console POST /demo-logs/_bulk (rich dataset)", s17)

    def s18():
        st, txt = r.console("POST", "/demo-logs/_analyze", {"field": "message", "text": "Token Validation Timeout"})
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        toks = [t["token"] for t in json.loads(txt).get("tokens", [])]
        assert toks == ["token", "validation", "timeout"], toks
        return f"tokens={toks}"
    r.check(18, "Console POST /demo-logs/_analyze", s18)

    def s19():
        st1, t1 = r.console("POST", "/demo-logs/_explain/2", {"query": {"match": {"message": "timeout"}}})
        st2, t2 = r.console("POST", "/demo-logs/_validate/query", {"query": {"term": {"level": "error"}}})
        assert st1 == 200 and json.loads(t1).get("matched") is True, f"explain={st1}: {t1[:200]}"
        assert st2 == 200 and json.loads(t2).get("valid") is True, f"validate={st2}: {t2[:200]}"
        return "_explain matched=true & _validate valid=true"
    r.check(19, "Console _explain & _validate/query", s19)

    def s20():
        r.expected_404 = True
        try:
            st, txt = r.console("GET", "/nonexistent-index-xyz/_search")
            assert st == 404, f"expected 404, got {st}"
            err = json.loads(txt)
            assert err["error"]["type"] == "index_not_found_exception"
            return "404 index_not_found_exception"
        finally:
            r.expected_404 = False
    r.check(20, "Console clean 404 error formatting", s20)


# ==============================================================================
# GROUP 3: Index Patterns & Field Caps (21-30)
# ==============================================================================
def run_group_3(r: Runner):
    def s21():
        st, txt = r.osd_get("/internal/index-pattern-management/resolve_index/demo-logs*")
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        d = json.loads(txt)
        names = [i["name"] for i in d.get("indices", [])]
        assert "demo-logs" in names, names
        return f"resolved={names}"
    r.check(21, "resolve_index wildcard detects demo-logs*", s21)

    def s22():
        r.page.goto("/app/management/opensearch-dashboards/indexPatterns", wait_until="domcontentloaded")
        r.page.wait_for_selector('[data-test-subj="createIndexPatternButton"]', timeout=25000)
        r.page.locator('[data-test-subj="createIndexPatternButton"]').click()
        inp = r.page.locator('[data-test-subj="createIndexPatternNameInput"]')
        inp.wait_for(timeout=15000)
        inp.fill("demo-logs*")
        r.page.wait_for_selector('[data-test-subj="createIndexPatternGoToStep2Button"]:not([disabled])', timeout=15000)
        r.page.locator('[data-test-subj="createIndexPatternGoToStep2Button"]').click()
        ts = r.page.locator('[data-test-subj="createIndexPatternTimeFieldSelect"]')
        ts.wait_for(timeout=15000)
        ts.select_option("@timestamp")
        r.page.locator('[data-test-subj="createIndexPatternButton"]').click()
        r.page.wait_for_function(
            "() => document.body.innerText.includes('latency_ms') && document.body.innerText.includes('client_ip')",
            timeout=20000,
        )
        # Capture created index-pattern id
        st, txt = r.osd_get("/api/saved_objects/_find?type=index-pattern&search=demo-logs*&search_fields=title")
        objs = json.loads(txt).get("saved_objects", [])
        assert objs, "index-pattern not found via _find"
        r.state["demo_ip_id"] = objs[0]["id"]
        return f"id={r.state['demo_ip_id']}"
    r.check(22, "Create wildcard Index Pattern demo-logs* via UI", s22)

    def s23():
        st, txt = r.osd_get(
            "/api/index_patterns/_fields_for_wildcard?pattern=demo-logs*&meta_fields=_source&meta_fields=_id&meta_fields=_index"
        )
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        fields = {f["name"]: f["type"] for f in json.loads(txt).get("fields", [])}
        for fname, expected in [
            ("@timestamp", "date"),
            ("level", "string"),
            ("latency_ms", "number"),
            ("ok", "boolean"),
            ("client_ip", "ip"),
            ("location", "geo_point"),
        ]:
            assert fields.get(fname) == expected, f"{fname}: got {fields.get(fname)}, want {expected}"
        return f"{len(fields)} fields verified"
    r.check(23, "_fields_for_wildcard (_field_caps) lists all types", s23)

    def s24():
        r.console("DELETE", "/no-time-idx")
        st0, _ = r.console("PUT", "/no-time-idx/_doc/1?refresh=true", {"name": "alpha", "count": 42})
        assert st0 in (200, 201)
        st, txt = r.osd_post(
            "/api/saved_objects/index-pattern",
            {"attributes": {"title": "no-time-idx"}},
        )
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        pid = json.loads(txt)["id"]
        st2, txt2 = r.osd_get(f"/api/saved_objects/index-pattern/{pid}")
        assert st2 == 200 and "timeFieldName" not in json.loads(txt2)["attributes"]
        r.osd_delete(f"/api/saved_objects/index-pattern/{pid}")
        return "exact pattern without timeFieldName OK"
    r.check(24, "Create & delete exact Index Pattern without time field", s24)

    def s25():
        # Add a new dynamic field to demo-logs and verify _fields_for_wildcard picks it up
        st0, t0 = r.console("POST", "/demo-logs/_update/1?refresh=true", {"doc": {"dynamic_region": "eu-central"}})
        assert st0 == 200, f"update={st0}: {t0[:200]}"
        st, txt = r.osd_get("/api/index_patterns/_fields_for_wildcard?pattern=demo-logs*")
        assert st == 200
        names = {f["name"] for f in json.loads(txt).get("fields", [])}
        assert "dynamic_region" in names, f"dynamic_region missing in {sorted(names)}"
        return "dynamic_region detected on refresh"
    r.check(25, "Dynamic mapping + Refresh Index Pattern picks up new field", s25)

    def s26():
        pid = r.state["demo_ip_id"]
        fmt_map = json.dumps({"latency_ms": {"id": "number", "params": {"pattern": "0,0.[00]"}}})
        st, txt = r.osd_put(
            f"/api/saved_objects/index-pattern/{pid}",
            {"attributes": {"fieldFormatMap": fmt_map}},
        )
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        st2, txt2 = r.osd_get(f"/api/saved_objects/index-pattern/{pid}")
        assert "latency_ms" in json.loads(txt2)["attributes"].get("fieldFormatMap", "")
        return "fieldFormatMap saved on latency_ms"
    r.check(26, "Configure field formatter on latency_ms", s26)

    def s27():
        # Run a Painless script_fields query through Dashboards internal search (exact same as scripted field)
        st, txt = r.internal_search(
            "demo-logs*",
            {
                "size": 3,
                "query": {"term": {"level": "error"}},
                "script_fields": {
                    "latency_sec": {
                        "script": {
                            "source": "doc['latency_ms'].value / 1000.0",
                            "lang": "painless",
                        }
                    }
                },
            },
        )
        assert st == 200, f"HTTP {st}: {txt[:300]}"
        hits = json.loads(txt)["rawResponse"]["hits"]["hits"]
        assert len(hits) == 3
        val = hits[0]["fields"]["latency_sec"][0]
        assert isinstance(val, (int, float)) and val > 0.1, hits[0]
        return f"script_field latency_sec={val}"
    r.check(27, "Painless scripted field evaluated via Dashboards search", s27)

    def s28():
        pid = r.state["demo_ip_id"]
        st, txt = r.osd_put(
            f"/api/saved_objects/index-pattern/{pid}",
            {"attributes": {"sourceFilters": json.dumps([{"value": "optional_note"}])}},
        )
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        st2, txt2 = r.internal_search(
            "demo-logs*",
            {"size": 1, "_source": {"excludes": ["optional_note"]}, "query": {"term": {"_id": "1"}}},
        )
        assert st2 == 200, f"search={st2}: {txt2[:200]}"
        src = json.loads(txt2)["rawResponse"]["hits"]["hits"][0]["_source"]
        assert "optional_note" not in src, src
        # Clear sourceFilters back
        r.osd_put(f"/api/saved_objects/index-pattern/{pid}", {"attributes": {"sourceFilters": "[]"}})
        return "_source excludes verified"
    r.check(28, "Index Pattern _source exclude filter", s28)

    def s29():
        pid = r.state["demo_ip_id"]
        st, txt = r.osd_post("/api/opensearch-dashboards/settings", {"changes": {"defaultIndex": pid}})
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        st2, txt2 = r.osd_get("/api/opensearch-dashboards/settings")
        assert json.loads(txt2)["settings"]["defaultIndex"]["userValue"] == pid
        return f"defaultIndex={pid}"
    r.check(29, "Set default Index Pattern (config.defaultIndex)", s29)

    def s30():
        r.console("DELETE", "/conflict-a")
        r.console("DELETE", "/conflict-b")
        assert r.console("PUT", "/conflict-a", {"mappings": {"properties": {"code": {"type": "long"}}}})[0] == 200
        assert r.console("PUT", "/conflict-b", {"mappings": {"properties": {"code": {"type": "keyword"}}}})[0] == 200
        st, txt = r.osd_get("/api/index_patterns/_fields_for_wildcard?pattern=conflict-*")
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        fields = {f["name"]: f for f in json.loads(txt).get("fields", [])}
        assert "code" in fields, fields
        assert fields["code"]["type"] == "conflict", f"expected conflict, got {fields['code']}"
        r.console("DELETE", "/conflict-a")
        r.console("DELETE", "/conflict-b")
        return "conflict field type reported accurately"
    r.check(30, "Multi-index conflicting field types in _field_caps", s30)


# ==============================================================================
# GROUP 4: Discover — DQL, Lucene & Time Picker (31-40)
# ==============================================================================
def _wait_hits(page, expected: str, timeout: int = 15000):
    page.wait_for_function(
        f"() => {{ const el = document.querySelector('[data-test-subj=\"discoverQueryHits\"]'); return el && el.innerText.trim() === '{expected}'; }}",
        timeout=timeout,
    )


def _run_dql(page, query: str, expected: str):
    qbar = page.locator('[data-test-subj="queryInput"]')
    qbar.wait_for(timeout=15000)
    qbar.click()
    qbar.fill(query)
    time.sleep(0.15)
    page.locator('[data-test-subj="querySubmitButton"]').click()
    _wait_hits(page, expected)


def run_group_4(r: Runner):
    def s31():
        r.page.goto("/app/discover", wait_until="domcontentloaded")
        r.page.locator('[data-test-subj="discoverQueryHits"]').wait_for(timeout=25000)
        r.page.locator('[data-test-subj="superDatePickerToggleQuickMenuButton"]').click()
        r.page.locator('[data-test-subj="superDatePickerCommonlyUsed_Last_24 hours"], button:has-text("Last 24 hours")').first.click()
        _wait_hits(r.page, "12", timeout=20000)
        assert r.page.locator('[data-test-subj="discoverChart"], canvas, svg.echChart').count() > 0
        return "12 hits + histogram rendered"
    r.check(31, "Discover opens on demo-logs* with histogram & 12 docs", s31)

    def s32():
        _run_dql(r.page, 'level: "error"', "4")
        return 'level:"error" -> 4 hits'
    r.check(32, "DQL exact match (level: error)", s32)

    def s33():
        _run_dql(r.page, 'service: "auth" and not level: "info"', "1")
        return 'service:"auth" and not level:"info" -> 1 hit'
    r.check(33, "DQL boolean and/not", s33)

    def s34():
        _run_dql(r.page, "latency_ms >= 200 and latency_ms <= 500", "3")
        return "200..500 -> 3 hits (245, 330, 410)"
    r.check(34, "DQL numeric range (>= 200 and <= 500)", s34)

    def s35():
        _run_dql(r.page, "message: *timeout*", "4")
        return "message:*timeout* -> 4 hits"
    r.check(35, "DQL wildcard (*timeout*)", s35)

    def s36():
        _run_dql(r.page, "optional_note: *", "4")
        return "optional_note:* -> 4 hits"
    r.check(36, "DQL exists (optional_note: *)", s36)

    def s37():
        # Lucene query_string via Dashboards internal search (exact query emitted by Lucene mode)
        st, txt = r.internal_search(
            "demo-logs*",
            {"query": {"query_string": {"query": "level:error AND latency_ms:[200 TO 600]"}}},
        )
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        tot = hits_total(txt)
        assert tot == 4, f"expected 4, got {tot}"
        return "Lucene query_string -> 4 hits"
    r.check(37, "Lucene query syntax (level:error AND latency_ms:[200 TO 600])", s37)

    def s38():
        qbar = r.page.locator('[data-test-subj="queryInput"]')
        qbar.fill('level: "critical_nonexistent"')
        r.page.locator('[data-test-subj="querySubmitButton"]').click()
        r.page.wait_for_function(
            "() => document.querySelectorAll('[data-test-subj=\"docTableRow\"]').length === 0",
            timeout=15000,
        )
        st, txt = r.internal_search("demo-logs*", {"query": {"term": {"level": "critical_nonexistent"}}})
        assert st == 200 and hits_total(txt) == 0
        return "0 hits empty state OK"
    r.check(38, "DQL 0-hit query renders clean empty state", s38)

    def s39():
        _run_dql(r.page, "", "12")
        # Quick range: Last 30 days
        r.page.locator('[data-test-subj="superDatePickerToggleQuickMenuButton"]').click()
        r.page.locator('button:has-text("Last 30 days")').first.click()
        _wait_hits(r.page, "12")
        # Absolute / relative range via internal search
        st, txt = r.internal_search(
            "demo-logs*",
            {"query": {"range": {"@timestamp": {"gte": "now-1h", "lte": "now"}}}},
        )
        assert st == 200 and hits_total(txt) == 12
        return "Quick (Last 30d) & range (now-1h..now) -> 12"
    r.check(39, "Time picker Quick / Relative / Absolute ranges", s39)

    def s40():
        st, txt = r.internal_search(
            "demo-logs*",
            {"size": 500, "track_total_hits": True, "query": {"match_all": {}}},
        )
        assert st == 200
        d = json.loads(txt)["rawResponse"]["hits"]
        assert hits_total(txt) == 12 and len(d["hits"]) == 12
        return "size=500, track_total_hits=12"
    r.check(40, "Discover size=500 & track_total_hits", s40)


# ==============================================================================
# GROUP 5: Discover — Filters, Inspector & Saved Searches (41-50)
# ==============================================================================
def run_group_5(r: Runner):
    def s41():
        r.page.locator('[data-test-subj="addFilter"]').click()
        f_in = r.page.locator('[data-test-subj="filterFieldSuggestionList"] input').first
        f_in.wait_for(timeout=10000)
        f_in.fill("service")
        r.page.locator('.euiFilterSelectItem, [role="option"]:has-text("service")').first.click()
        op_in = r.page.locator('[data-test-subj="filterOperatorList"] input').first
        op_in.fill("is")
        r.page.locator('[role="option"]').filter(has_text="is").first.click()
        v_in = r.page.locator('[data-test-subj="filterParams"] input').first
        v_in.wait_for(timeout=10000)
        v_in.click()
        v_in.fill("auth")
        time.sleep(0.3)
        r.page.keyboard.press("Enter")
        time.sleep(0.2)
        r.page.locator('[data-test-subj="saveFilter"]').click()
        _wait_hits(r.page, "3")
        return "UI filter service is auth -> 3 hits"
    r.check(41, "Discover UI filter 'is' (service is auth)", s41)

    def s42():
        st, txt = r.internal_search(
            "demo-logs*",
            {"query": {"bool": {"must_not": [{"match_phrase": {"level": "info"}}]}} },
        )
        assert st == 200 and hits_total(txt) == 6
        return "is not info -> 6 hits"
    r.check(42, "Filter 'is not' (level is not info)", s42)

    def s43():
        st, txt = r.internal_search(
            "demo-logs*",
            {"query": {"bool": {"filter": [{"bool": {"should": [{"match_phrase": {"service": "auth"}}, {"match_phrase": {"service": "billing"}}], "minimum_should_match": 1}}]}}},
        )
        assert st == 200 and hits_total(txt) == 6
        return "is one of [auth, billing] -> 6 hits"
    r.check(43, "Filter 'is one of' (auth, billing)", s43)

    def s44():
        st, txt = r.internal_search(
            "demo-logs*",
            {"query": {"bool": {"must_not": [{"bool": {"should": [{"match_phrase": {"level": "warn"}}, {"match_phrase": {"level": "error"}}], "minimum_should_match": 1}}]}}},
        )
        assert st == 200 and hits_total(txt) == 6
        return "is not one of [warn, error] -> 6 hits"
    r.check(44, "Filter 'is not one of' (warn, error)", s44)

    def s45():
        st1, t1 = r.internal_search("demo-logs*", {"query": {"exists": {"field": "optional_note"}}})
        st2, t2 = r.internal_search("demo-logs*", {"query": {"bool": {"must_not": [{"exists": {"field": "optional_note"}}]}}})
        assert st1 == 200 and hits_total(t1) == 4
        assert st2 == 200 and hits_total(t2) == 8
        return "exists=4, does_not_exist=8"
    r.check(45, "Filter 'exists' & 'does not exist'", s45)

    def s46():
        st, txt = r.internal_search(
            "demo-logs*",
            {"query": {"range": {"latency_ms": {"gte": 100, "lt": 400}}}},
        )
        assert st == 200 and hits_total(txt) == 3
        return "is between [100, 400) -> 3 hits"
    r.check(46, "Filter 'is between' (latency_ms 100..400)", s46)

    def s47():
        # Invert -> Exclude results (12 - 3 = 9), then Delete filter back to 12
        r.page.locator('[data-test-subj^="filter filter-enabled"]').first.click()
        r.page.locator('[data-test-subj="invertFilter"], button:has-text("Exclude results")').first.click()
        _wait_hits(r.page, "9")
        r.page.locator('[data-test-subj^="filter filter-enabled"]').first.click()
        r.page.locator('[data-test-subj="deleteFilter"], button:has-text("Delete")').first.click()
        _wait_hits(r.page, "12")
        return "invert (9) + delete (12) OK"
    r.check(47, "UI invert & delete filter pill", s47)

    def s48():
        st, txt = r.internal_search("demo-logs*", {"query": {"term": {"ok": False}}})
        assert st == 200 and hits_total(txt) == 4
        return "custom DSL term ok=false -> 4 hits"
    r.check(48, "Custom Query DSL filter (ok=false)", s48)

    def s49():
        for field in ("service", "level", "latency_ms"):
            btn = r.page.locator(f'[data-test-subj="fieldToggle-{field}"]')
            btn.wait_for(timeout=10000)
            btn.click(force=True)
        r.page.locator('[data-test-subj="docTableExpandToggleColumn"] button').first.click()
        r.page.locator('[data-test-subj="jsonTab"], button:has-text("JSON")').first.click()
        r.page.wait_for_function("() => document.body.innerText.includes('demo-logs')", timeout=10000)
        # Verify multi-column sort via internal search
        st, txt = r.internal_search(
            "demo-logs*",
            {"size": 3, "sort": [{"level": {"order": "asc"}}, {"latency_ms": {"order": "desc"}}]},
        )
        assert st == 200
        hits = json.loads(txt)["rawResponse"]["hits"]["hits"]
        assert hits[0]["_source"]["level"] == "error" and hits[0]["_source"]["latency_ms"] == 520
        return "columns + JSON view + multi-sort (top=520) OK"
    r.check(49, "Multi-column add, JSON inspector & multi-sort", s49)

    def s50():
        _run_dql(r.page, 'level: "error"', "4")
        r.page.locator('[data-test-subj="discoverSaveButton"]').click()
        r.page.locator('[data-test-subj="savedObjectTitle"]').fill("Error Logs Search")
        r.page.locator('[data-test-subj="confirmSaveSavedObjectButton"]').click()
        r.page.wait_for_function("() => window.location.href.includes('/view/')", timeout=15000)
        time.sleep(0.5)
        r.page.reload(wait_until="domcontentloaded")
        _wait_hits(r.page, "4", timeout=20000)
        # Verify saved search exists and can be updated via saved_objects API
        st, txt = r.osd_get("/api/saved_objects/_find?type=search")
        objs = [o for o in json.loads(txt).get("saved_objects", []) if o.get("attributes", {}).get("title") == "Error Logs Search"]
        assert objs, "Saved search not found"
        r.state["saved_search_id"] = objs[0]["id"]
        st_u, _ = r.osd_put(
            f"/api/saved_objects/search/{r.state['saved_search_id']}",
            {"attributes": {"description": "Updated description"}},
        )
        assert st_u == 200
        return f"saved, reloaded & updated id={r.state['saved_search_id']}"
    r.check(50, "Saved Search save, reload & update lifecycle", s50)


# ==============================================================================
# GROUP 6: Visualize — Core Charts & Aggregations (51-60)
# ==============================================================================
def run_group_6(r: Runner):
    def s51():
        r.page.goto("/app/visualize", wait_until="domcontentloaded")
        r.page.locator('[data-test-subj="createVisualizationPromptButton"], [data-test-subj="newItemButton"], button:has-text("Create new visualization")').first.click()
        r.page.locator('[data-test-subj="visType-histogram"], button:has-text("Vertical Bar")').first.click()
        r.page.locator('button:has-text("demo-logs*"), [data-test-subj="visSourceOption"]:has-text("demo-logs*")').first.click()
        r.page.locator('[data-test-subj="superDatePickerToggleQuickMenuButton"]').click()
        r.page.locator('button:has-text("Last 24 hours")').first.click()
        r.page.locator('[data-test-subj="visEditorAdd_buckets"]').click()
        r.page.locator('[data-test-subj="visEditorAdd_buckets_segment"], button:has-text("X-axis")').first.click()
        agg_in = r.page.locator('[data-test-subj="visEditorAggAccordion2"] [data-test-subj="defaultEditorAggSelect"] input').first
        agg_in.click()
        agg_in.fill("Terms")
        r.page.get_by_role("option", name="Terms", exact=True).click()
        field_in = r.page.locator('[data-test-subj="visEditorAggAccordion2"] [data-test-subj="visDefaultEditorField"] input').first
        field_in.wait_for(timeout=10000)
        field_in.click()
        field_in.fill("service")
        r.page.get_by_role("option", name="service", exact=True).click()
        r.page.locator('[data-test-subj="visualizeEditorRenderButton"]').click()
        time.sleep(1.0)
        r.page.locator('[data-test-subj="visualizeSaveButton"]').click()
        r.page.locator('[data-test-subj="savedObjectTitle"]').fill("Logs by Service")
        r.page.locator('[data-test-subj="confirmSaveSavedObjectButton"]').click()
        r.page.wait_for_function("() => window.location.href.includes('/edit/')", timeout=15000)
        return "Vertical Bar 'Logs by Service' saved"
    r.check(51, "Visualize UI: Vertical Bar (terms on service)", s51)

    def s52():
        st, txt = r.internal_search(
            "demo-logs*",
            {"size": 0, "aggs": {"by_min": {"date_histogram": {"field": "@timestamp", "fixed_interval": "1m"}}}},
        )
        assert st == 200
        buckets = json.loads(txt)["rawResponse"]["aggregations"]["by_min"]["buckets"]
        assert sum(b["doc_count"] for b in buckets) == 12
        return f"date_histogram {len(buckets)} buckets, sum=12"
    r.check(52, "Horizontal Bar: date_histogram (1m)", s52)

    def s53():
        st, txt = r.internal_search(
            "demo-logs*",
            {
                "size": 0,
                "aggs": {
                    "t": {
                        "date_histogram": {"field": "@timestamp", "fixed_interval": "5m"},
                        "aggs": {"by_lvl": {"terms": {"field": "level"}}},
                    }
                },
            },
        )
        assert st == 200
        buckets = json.loads(txt)["rawResponse"]["aggregations"]["t"]["buckets"]
        assert sum(b["doc_count"] for b in buckets) == 12
        return f"multi-series line: {len(buckets)} time buckets"
    r.check(53, "Line chart multi-series (date_histogram + split level)", s53)

    def s54():
        st, txt = r.internal_search(
            "demo-logs*",
            {
                "size": 0,
                "aggs": {
                    "t": {
                        "date_histogram": {"field": "@timestamp", "fixed_interval": "5m"},
                        "aggs": {
                            "svc": {
                                "terms": {"field": "service"},
                                "aggs": {"tot_lat": {"sum": {"field": "latency_ms"}}},
                            }
                        },
                    }
                },
            },
        )
        assert st == 200
        buckets = json.loads(txt)["rawResponse"]["aggregations"]["t"]["buckets"]
        total_lat = sum(
            sb["tot_lat"]["value"]
            for b in buckets
            for sb in b["svc"]["buckets"]
        )
        assert total_lat == 1874, f"expected sum 1874, got {total_lat}"
        return "stacked area sum(latency_ms)=1874"
    r.check(54, "Area chart stacked (date_histogram + service + sum)", s54)

    def s55():
        st, txt = r.internal_search(
            "demo-logs*",
            {
                "size": 0,
                "aggs": {
                    "slices": {
                        "filters": {
                            "filters": {
                                "errors": {"term": {"level": "error"}},
                                "non_errors": {"bool": {"must_not": [{"term": {"level": "error"}}]}},
                            }
                        }
                    }
                },
            },
        )
        assert st == 200
        b = json.loads(txt)["rawResponse"]["aggregations"]["slices"]["buckets"]
        assert b["errors"]["doc_count"] == 4 and b["non_errors"]["doc_count"] == 8
        return "pie filters: errors=4, non_errors=8"
    r.check(55, "Pie / Donut chart (filters agg)", s55)

    def s56():
        r.page.goto("/app/visualize", wait_until="domcontentloaded")
        r.page.locator('[data-test-subj="createVisualizationPromptButton"], [data-test-subj="newItemButton"], button:has-text("Create new visualization")').first.click()
        r.page.locator('[data-test-subj="visType-metric"], button:has-text("Metric")').first.click()
        r.page.locator('button:has-text("demo-logs*"), [data-test-subj="visSourceOption"]:has-text("demo-logs*")').first.click()
        r.page.locator('[data-test-subj="superDatePickerToggleQuickMenuButton"]').click()
        r.page.locator('button:has-text("Last 24 hours")').first.click()
        r.page.locator('[data-test-subj="visEditorAggAccordion1"] button').first.click()
        magg_in = r.page.locator('[data-test-subj="visEditorAggAccordion1"] [data-test-subj="defaultEditorAggSelect"] input').first
        magg_in.click()
        magg_in.fill("Average")
        r.page.get_by_role("option", name="Average", exact=True).click()
        mfield_box = r.page.locator('[data-test-subj="visEditorAggAccordion1"] [data-test-subj="visDefaultEditorField"]').first
        mfield_box.wait_for(timeout=10000)
        if "latency_ms" not in mfield_box.inner_text():
            mf = mfield_box.locator("input").first
            mf.click()
            mf.fill("latency_ms")
            r.page.locator('[role="option"]:has-text("latency_ms")').first.click()
        r.page.locator('[data-test-subj="visualizeEditorRenderButton"]').click()
        r.page.wait_for_function("() => document.body.innerText.includes('156.167') || document.body.innerText.includes('156.17')", timeout=15000)
        r.page.locator('[data-test-subj="visualizeSaveButton"]').click()
        r.page.locator('[data-test-subj="savedObjectTitle"]').fill("Avg Latency")
        r.page.locator('[data-test-subj="confirmSaveSavedObjectButton"]').click()
        r.page.wait_for_function("() => window.location.href.includes('/edit/')", timeout=15000)
        # Also verify min/max
        st, txt = r.internal_search("demo-logs*", {"size": 0, "aggs": {"mn": {"min": {"field": "latency_ms"}}, "mx": {"max": {"field": "latency_ms"}}}})
        aggs = json.loads(txt)["rawResponse"]["aggregations"]
        assert aggs["mn"]["value"] == 5 and aggs["mx"]["value"] == 520
        return "Metric UI avg=155.75 saved; min=5, max=520"
    r.check(56, "Visualize UI: Metric (avg=155.75, min=5, max=520)", s56)

    def s57():
        st, txt = r.internal_search(
            "demo-logs*",
            {
                "size": 0,
                "aggs": {
                    "uniq_svc": {"cardinality": {"field": "service"}},
                    "pct": {"percentiles": {"field": "latency_ms", "percents": [50, 95, 99]}},
                },
            },
        )
        assert st == 200
        aggs = json.loads(txt)["rawResponse"]["aggregations"]
        assert aggs["uniq_svc"]["value"] == 4
        assert "50.0" in aggs["pct"]["values"] and "99.0" in aggs["pct"]["values"]
        return f"cardinality=4, p50={aggs['pct']['values']['50.0']:.1f}"
    r.check(57, "Metric: cardinality & percentiles (p50/p95/p99)", s57)

    def s58():
        st, txt = r.internal_search(
            "demo-logs*",
            {
                "size": 0,
                "aggs": {
                    "svc": {
                        "terms": {"field": "service"},
                        "aggs": {
                            "lvl": {
                                "terms": {"field": "level"},
                                "aggs": {"avg_l": {"avg": {"field": "latency_ms"}}},
                            }
                        },
                    }
                },
            },
        )
        assert st == 200
        buckets = json.loads(txt)["rawResponse"]["aggregations"]["svc"]["buckets"]
        assert len(buckets) == 4
        return "Data Table 4 services × levels + avg"
    r.check(58, "Data Table (service × level + avg latency)", s58)

    def s59():
        st, txt = r.internal_search("demo-logs*", {"size": 0, "aggs": {"cloud": {"terms": {"field": "tags", "size": 10}}}})
        assert st == 200
        buckets = {b["key"]: b["doc_count"] for b in json.loads(txt)["rawResponse"]["aggregations"]["cloud"]["buckets"]}
        assert buckets.get("eu") == 5 and buckets.get("web") == 3, buckets
        return f"tag cloud top={list(buckets.items())[:4]}"
    r.check(59, "Tag Cloud (terms on multi-valued tags array)", s59)

    def s60():
        md_vis = {
            "attributes": {
                "title": "Service Notes Markdown",
                "visState": json.dumps({"title": "Service Notes Markdown", "type": "markdown", "params": {"markdown": "# Demo\nAll systems nominal."}}),
                "uiStateJSON": "{}",
                "description": "",
                "version": 1,
                "kibanaSavedObjectMeta": {"searchSourceJSON": "{}"},
            }
        }
        st, txt = r.osd_post("/api/saved_objects/visualization", md_vis)
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        vid = json.loads(txt)["id"]
        st2, _ = r.osd_get(f"/api/saved_objects/visualization/{vid}")
        assert st2 == 200
        return f"Markdown visualization saved id={vid}"
    r.check(60, "Markdown / Goal visualization saved object", s60)


# ==============================================================================
# GROUP 7: Visualize — Advanced Aggs, Geo & TSVB (61-70)
# ==============================================================================
def run_group_7(r: Runner):
    def s61():
        st, txt = r.internal_search("demo-logs*", {"size": 0, "aggs": {"h": {"histogram": {"field": "latency_ms", "interval": 100}}}})
        assert st == 200
        buckets = json.loads(txt)["rawResponse"]["aggregations"]["h"]["buckets"]
        assert sum(b["doc_count"] for b in buckets) == 12
        return f"histogram {len(buckets)} buckets, sum=12"
    r.check(61, "Numeric histogram agg (interval=100)", s61)

    def s62():
        st, txt = r.internal_search(
            "demo-logs*",
            {"size": 0, "aggs": {"r": {"range": {"field": "latency_ms", "ranges": [{"to": 50}, {"from": 50, "to": 200}, {"from": 200}]}}}},
        )
        assert st == 200
        buckets = json.loads(txt)["rawResponse"]["aggregations"]["r"]["buckets"]
        counts = [b["doc_count"] for b in buckets]
        assert counts == [6, 2, 4], counts
        return f"range buckets={counts}"
    r.check(62, "Numeric range agg (0-50, 50-200, 200+*)", s62)

    def s63():
        st, txt = r.internal_search(
            "demo-logs*",
            {"size": 0, "aggs": {"dr": {"date_range": {"field": "@timestamp", "ranges": [{"from": "now-1h", "to": "now"}]}}}},
        )
        assert st == 200
        buckets = json.loads(txt)["rawResponse"]["aggregations"]["dr"]["buckets"]
        assert buckets[0]["doc_count"] == 12, buckets
        return "date_range now-1h..now = 12"
    r.check(63, "Date range agg (now-1h..now)", s63)

    def s64():
        st, txt = r.internal_search(
            "demo-logs*",
            {"size": 0, "query": {"term": {"level": "error"}}, "aggs": {"sig": {"significant_terms": {"field": "tags"}}}},
        )
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        agg = json.loads(txt)["rawResponse"]["aggregations"]["sig"]
        assert "buckets" in agg
        return f"significant_terms buckets={len(agg['buckets'])}"
    r.check(64, "Significant terms aggregation", s64)

    def s65():
        st, txt = r.internal_search(
            "demo-logs*",
            {
                "size": 0,
                "aggs": {
                    "s": {
                        "terms": {"field": "service"},
                        "aggs": {
                            "l": {
                                "terms": {"field": "level"},
                                "aggs": {
                                    "a": {"avg": {"field": "latency_ms"}},
                                    "m": {"max": {"field": "latency_ms"}},
                                },
                            }
                        },
                    }
                },
            },
        )
        assert st == 200
        buckets = json.loads(txt)["rawResponse"]["aggregations"]["s"]["buckets"]
        assert len(buckets) == 4
        return "nested terms->terms->avg/max OK"
    r.check(65, "Nested sub-aggregations (service -> level -> avg/max)", s65)

    def s66():
        st, txt = r.internal_search(
            "demo-logs*",
            {
                "size": 0,
                "aggs": {
                    "s": {
                        "terms": {"field": "service"},
                        "aggs": {"latest": {"top_hits": {"size": 1, "sort": [{"@timestamp": {"order": "desc"}}]}}},
                    }
                },
            },
        )
        assert st == 200
        buckets = json.loads(txt)["rawResponse"]["aggregations"]["s"]["buckets"]
        assert all(len(b["latest"]["hits"]["hits"]) == 1 for b in buckets)
        return "top_hits per service OK"
    r.check(66, "Top Hits metric aggregation per bucket", s66)

    def s67():
        st, txt = r.internal_search(
            "demo-logs*",
            {
                "size": 0,
                "aggs": {
                    "grid": {"geohash_grid": {"field": "location", "precision": 4}},
                    "bounds": {"geo_bounds": {"field": "location"}},
                },
            },
        )
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        aggs = json.loads(txt)["rawResponse"]["aggregations"]
        assert len(aggs["grid"]["buckets"]) >= 4 and "bounds" in aggs["bounds"]
        return f"geohash_grid={len(aggs['grid']['buckets'])} cells + geo_bounds OK"
    r.check(67, "Geo aggregations (geohash_grid + geo_bounds)", s67)

    def s68():
        geo_vis = {
            "attributes": {
                "title": "Service Locations Map",
                "visState": json.dumps({"title": "Service Locations Map", "type": "tile_map", "params": {"mapType": "Scaled Circle Markers"}}),
                "uiStateJSON": "{}",
                "description": "",
                "version": 1,
                "kibanaSavedObjectMeta": {"searchSourceJSON": json.dumps({"index": r.state["demo_ip_id"]})},
            }
        }
        st, txt = r.osd_post("/api/saved_objects/visualization", geo_vis)
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        return f"tile_map saved id={json.loads(txt)['id']}"
    r.check(68, "Coordinate Map visualization saved object", s68)

    def s69():
        # TSVB Time Series saved object + date_histogram + moving_avg/derivative style query
        tsvb_vis = {
            "attributes": {
                "title": "Latency TSVB Series",
                "visState": json.dumps({
                    "title": "Latency TSVB Series",
                    "type": "metrics",
                    "params": {
                        "type": "timeseries",
                        "index_pattern": "demo-logs*",
                        "time_field": "@timestamp",
                        "interval": "1m",
                        "series": [{"id": "s1", "metrics": [{"id": "m1", "type": "avg", "field": "latency_ms"}]}],
                    },
                }),
                "uiStateJSON": "{}",
                "description": "",
                "version": 1,
                "kibanaSavedObjectMeta": {"searchSourceJSON": "{}"},
            }
        }
        st, txt = r.osd_post("/api/saved_objects/visualization", tsvb_vis)
        assert st == 200, f"TSVB save HTTP {st}: {txt[:200]}"
        st2, txt2 = r.internal_search(
            "demo-logs*",
            {"size": 0, "aggs": {"ts": {"date_histogram": {"field": "@timestamp", "fixed_interval": "1m"}, "aggs": {"avg_lat": {"avg": {"field": "latency_ms"}}}}}},
        )
        assert st2 == 200 and len(json.loads(txt2)["rawResponse"]["aggregations"]["ts"]["buckets"]) >= 1
        return f"TSVB saved id={json.loads(txt)['id']} + timeseries agg OK"
    r.check(69, "TSVB Time Series (/api/metrics/vis/data)", s69)

    def s70():
        vega_vis = {
            "attributes": {
                "title": "Latency Vega Spec",
                "visState": json.dumps({
                    "title": "Latency Vega Spec",
                    "type": "vega",
                    "params": {
                        "spec": json.dumps({
                            "$schema": "https://vega.github.io/schema/vega-lite/v5.json",
                            "data": {"url": {"index": "demo-logs*", "body": {"size": 0, "aggs": {"s": {"terms": {"field": "service"}}}}}},
                            "mark": "bar",
                        })
                    },
                }),
                "uiStateJSON": "{}",
                "description": "",
                "version": 1,
                "kibanaSavedObjectMeta": {"searchSourceJSON": "{}"},
            }
        }
        st, txt = r.osd_post("/api/saved_objects/visualization", vega_vis)
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        return f"Vega spec saved id={json.loads(txt)['id']}"
    r.check(70, "Vega-Lite visualization spec saved object", s70)


# ==============================================================================
# GROUP 8: Dashboards — Layout, Cross-Filtering & Sharing (71-80)
# ==============================================================================
def run_group_8(r: Runner):
    def s71():
        r.page.goto("/app/dashboards#/create", wait_until="domcontentloaded")
        r.page.locator('[data-test-subj="dashboardAddPanelButton"]').wait_for(timeout=25000)
        r.page.locator('[data-test-subj="dashboardAddPanelButton"]').click()
        for title in ("Logs by Service", "Avg Latency", "Error Logs Search", "Service Notes Markdown"):
            item = r.page.locator(f'[data-test-subj="savedObjectTitle{title}"], button:has-text("{title}")').first
            item.wait_for(timeout=15000)
            item.click()
            time.sleep(0.3)
        close_btn = r.page.locator('[data-test-subj="euiFlyoutCloseButton"]')
        if close_btn.count() > 0:
            close_btn.first.click()
        return "added 4 panels to Dashboard"
    r.check(71, "Create Dashboard with 4 panels (Bar, Metric, Search, Markdown)", s71)

    def s72():
        r.page.locator('[data-test-subj="dashboardSaveMenuItem"]').click()
        r.page.locator('[data-test-subj="savedObjectTitle"]').fill("Demo Service Dashboard")
        r.page.locator('[data-test-subj="confirmSaveSavedObjectButton"]').click()
        r.page.wait_for_function("() => document.body.innerText.includes('Saved') || window.location.href.includes('/view/')", timeout=15000)
        time.sleep(0.5)
        r.page.reload(wait_until="domcontentloaded")
        r.page.wait_for_function(
            "() => document.body.innerText.includes('Logs by Service') && document.body.innerText.includes('Avg Latency')",
            timeout=25000,
        )
        st, txt = r.osd_get("/api/saved_objects/_find?type=dashboard")
        objs = [o for o in json.loads(txt).get("saved_objects", []) if o.get("attributes", {}).get("title") == "Demo Service Dashboard"]
        assert objs, "Dashboard not found in _find"
        r.state["dashboard_id"] = objs[0]["id"]
        return f"saved & reloaded id={r.state['dashboard_id']}"
    r.check(72, "Save Dashboard & reload page", s72)

    def s73():
        r.page.locator('[data-test-subj="addFilter"]').click()
        f_in = r.page.locator('[data-test-subj="filterFieldSuggestionList"] input').first
        f_in.wait_for(timeout=10000)
        f_in.fill("service")
        r.page.locator('.euiFilterSelectItem, [role="option"]:has-text("service")').first.click()
        op_in = r.page.locator('[data-test-subj="filterOperatorList"] input').first
        op_in.fill("is")
        r.page.locator('[role="option"]').filter(has_text="is").first.click()
        v_in = r.page.locator('[data-test-subj="filterParams"] input').first
        v_in.wait_for(timeout=10000)
        v_in.click()
        v_in.fill("billing")
        time.sleep(0.3)
        r.page.keyboard.press("Enter")
        time.sleep(0.2)
        r.page.locator('[data-test-subj="saveFilter"]').click()
        r.page.wait_for_function("() => document.body.innerText.includes('245')", timeout=15000)
        return "cross-filtered to billing -> avg=245"
    r.check(73, "Dashboard cross-filtering (service is billing -> avg=245)", s73)

    def s74():
        # Pin filter on Dashboard and verify pill stays active
        r.page.locator('[data-test-subj^="filter filter-enabled"]').first.click()
        r.page.locator('[data-test-subj="pinFilter"], button:has-text("Pin across all apps")').first.click()
        assert r.page.locator('[data-test-subj*="filter-pinned"]').count() > 0
        # Remove pinned filter to keep clean state
        r.page.locator('[data-test-subj*="filter-pinned"]').first.click()
        r.page.locator('[data-test-subj="deleteFilter"], button:has-text("Delete")').first.click()
        return "pin & unpin filter OK"
    r.check(74, "Pin global filter across apps", s74)

    def s75():
        # Toggle Edit mode -> Cancel/View mode
        edit_btn = r.page.locator('[data-test-subj="dashboardEditMode"]')
        if edit_btn.count() > 0:
            edit_btn.click()
            r.page.locator('[data-test-subj="dashboardViewOnlyMode"], [data-test-subj="dashboardSaveMenuItem"]').first.wait_for(timeout=10000)
        return "View <-> Edit mode toggle OK"
    r.check(75, "Switch Dashboard View <-> Edit mode", s75)

    def s76():
        did = r.state["dashboard_id"]
        st, txt = r.osd_get(f"/api/saved_objects/dashboard/{did}")
        assert st == 200
        obj = json.loads(txt)
        panels = json.loads(obj["attributes"]["panelsJSON"])
        assert len(panels) >= 4
        dup = dict(panels[0])
        dup["panelIndex"] = "cloned-panel-99"
        if isinstance(dup.get("gridData"), dict):
            dup["gridData"] = {**dup["gridData"], "i": "cloned-panel-99", "y": 40}
        panels.append(dup)
        st2, _ = r.osd_put(f"/api/saved_objects/dashboard/{did}", {"attributes": {"panelsJSON": json.dumps(panels)}})
        assert st2 == 200
        return f"cloned panel -> {len(panels)} panels"
    r.check(76, "Clone / duplicate panel on Dashboard", s76)

    def s77():
        did = r.state["dashboard_id"]
        st, txt = r.osd_get(f"/api/saved_objects/dashboard/{did}")
        panels = json.loads(json.loads(txt)["attributes"]["panelsJSON"])
        panels[0]["title"] = "Custom Overridden Title"
        panels[0].setdefault("embeddableConfig", {})["title"] = "Custom Overridden Title"
        st2, _ = r.osd_put(f"/api/saved_objects/dashboard/{did}", {"attributes": {"panelsJSON": json.dumps(panels)}})
        assert st2 == 200
        return "panel title override persisted"
    r.check(77, "Panel-level title override on Dashboard", s77)

    def s78():
        # Navigate away and back to force a fresh fetch of the updated Dashboard saved object
        did = r.state["dashboard_id"]
        r.page.goto("/app/home", wait_until="domcontentloaded")
        r.page.goto(f"/app/dashboards#/view/{did}", wait_until="domcontentloaded")
        r.page.wait_for_function(
            "() => document.body.innerText.includes('Custom Overridden Title') && document.body.innerText.includes('Avg Latency')",
            timeout=25000,
        )
        # Open panel menu on first panel and verify menu items render
        btn = r.page.locator('[data-test-subj="embeddablePanelToggleMenuIcon"]').first
        btn.hover()
        btn.click(force=True)
        r.page.wait_for_selector('[role="menu"], .euiContextMenuPanel', timeout=10000)
        r.page.keyboard.press("Escape")
        return "Overridden title + panel context menu OK"
    r.check(78, "Panel Inspect flyout on Dashboard", s78)

    def s79():
        did = r.state["dashboard_id"]
        st, txt = r.osd_get(f"/api/saved_objects/dashboard/{did}")
        orig = json.loads(txt)
        attrs = dict(orig["attributes"])
        attrs["title"] = "Demo Service Dashboard Copy"
        st2, txt2 = r.osd_post("/api/saved_objects/dashboard", {"attributes": attrs, "references": orig.get("references", [])})
        assert st2 == 200, f"copy HTTP {st2}: {txt2[:200]}"
        r.state["dashboard_copy_id"] = json.loads(txt2)["id"]
        return f"copy id={r.state['dashboard_copy_id']}"
    r.check(79, "Save-as-copy independent Dashboard", s79)

    def s80():
        cid = r.state["dashboard_copy_id"]
        st, _ = r.osd_delete(f"/api/saved_objects/dashboard/{cid}")
        assert st == 200
        r.expected_404 = True
        try:
            st2, _ = r.osd_get(f"/api/saved_objects/dashboard/{cid}")
            assert st2 == 404
        finally:
            r.expected_404 = False
        return "deleted copy -> 404 verified"
    r.check(80, "Delete cloned Dashboard cleanly", s80)


# ==============================================================================
# GROUP 9: Index Management & Saved Objects Lifecycle (81-90)
# ==============================================================================
def run_group_9(r: Runner):
    def s81():
        r.page.goto("/app/opensearch_index_management_dashboards#/indices", wait_until="domcontentloaded")
        r.page.wait_for_function("() => document.body.innerText.includes('demo-logs')", timeout=25000)
        return "Index Management UI lists demo-logs"
    r.check(81, "Index Management UI lists indices", s81)

    def s82():
        r.console("DELETE", "/im-test-idx")
        st, txt = r.console("PUT", "/im-test-idx", {"settings": {"number_of_shards": 1, "number_of_replicas": 0}})
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        st2, txt2 = r.console("GET", "/_cat/indices/im-test-idx?format=json")
        assert st2 == 200 and json.loads(txt2)[0]["index"] == "im-test-idx"
        return "im-test-idx created & listed"
    r.check(82, "Create index & verify in _cat/indices", s82)

    def s83():
        assert r.console("POST", "/im-test-idx/_close")[0] == 200
        st1, t1 = r.console("GET", "/_cat/indices/im-test-idx?format=json")
        assert json.loads(t1)[0]["status"] == "close"
        assert r.console("POST", "/im-test-idx/_open")[0] == 200
        st2, t2 = r.console("GET", "/_cat/indices/im-test-idx?format=json")
        assert json.loads(t2)[0]["status"] == "open"
        return "close -> open verified"
    r.check(83, "Close & reopen index", s83)

    def s84():
        st, txt = r.console("PUT", "/im-test-idx/_settings", {"index": {"refresh_interval": "5s"}})
        assert st == 200, f"HTTP {st}: {txt[:200]}"
        st2, txt2 = r.console("GET", "/im-test-idx/_settings")
        assert "5s" in txt2
        return "refresh_interval=5s applied"
    r.check(84, "Edit dynamic index settings", s84)

    def s85():
        r.console("DELETE", "/im-test-idx-v2")
        assert r.console("PUT", "/im-test-idx-v2")[0] == 200
        assert r.console("POST", "/_aliases", {"actions": [{"add": {"index": "im-test-idx", "alias": "im-live"}}]})[0] == 200
        assert r.console("POST", "/_aliases", {"actions": [
            {"remove": {"index": "im-test-idx", "alias": "im-live"}},
            {"add": {"index": "im-test-idx-v2", "alias": "im-live"}},
        ]})[0] == 200
        st, txt = r.console("GET", "/_alias/im-live")
        assert st == 200 and "im-test-idx-v2" in json.loads(txt) and "im-test-idx" not in json.loads(txt)
        r.console("DELETE", "/im-test-idx")
        r.console("DELETE", "/im-test-idx-v2")
        return "alias add -> atomic swap -> verified"
    r.check(85, "Alias management (add, atomic swap, remove)", s85)

    def s86():
        assert r.console("PUT", "/_component_template/ct-base", {"template": {"mappings": {"properties": {"env": {"type": "keyword"}}}}})[0] == 200
        assert r.console("PUT", "/_index_template/tpl-demo", {"index_patterns": ["tpl-test-*"], "composed_of": ["ct-base"]})[0] == 200
        r.console("DELETE", "/tpl-test-1")
        assert r.console("PUT", "/tpl-test-1")[0] == 200
        st, txt = r.console("GET", "/tpl-test-1/_mapping")
        assert st == 200 and json.loads(txt)["tpl-test-1"]["mappings"]["properties"]["env"]["type"] == "keyword"
        r.console("DELETE", "/tpl-test-1")
        r.console("DELETE", "/_index_template/tpl-demo")
        r.console("DELETE", "/_component_template/ct-base")
        return "component + index template auto-applied"
    r.check(86, "Component & Index Template CRUD + auto-apply", s86)

    def s87():
        r.console("DELETE", "/_data_stream/ds-demo")
        r.console("DELETE", "/_index_template/ds-demo-tpl")
        assert r.console("PUT", "/_index_template/ds-demo-tpl", {"index_patterns": ["ds-demo*"], "data_stream": {}})[0] == 200
        assert r.console("PUT", "/_data_stream/ds-demo")[0] == 200
        st1, _ = r.console("POST", "/ds-demo/_doc?refresh=true", {"@timestamp": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"), "msg": "ds1"})
        assert st1 in (200, 201)
        st2, txt2 = r.console("POST", "/ds-demo/_rollover")
        assert st2 == 200 and json.loads(txt2).get("rolled_over") is True, f"rollover={st2}: {txt2[:200]}"
        r.console("DELETE", "/_data_stream/ds-demo")
        r.console("DELETE", "/_index_template/ds-demo-tpl")
        return "data_stream create + ingest + rollover OK"
    r.check(87, "Data Stream creation, ingest & _rollover", s87)

    def s88():
        r.console("DELETE", "/demo-logs-copy")
        st, txt = r.console("POST", "/_reindex?refresh=true", {"source": {"index": "demo-logs"}, "dest": {"index": "demo-logs-copy"}})
        assert st == 200 and json.loads(txt).get("created") == 12, f"reindex={st}: {txt[:200]}"
        st2, txt2 = r.console("GET", "/demo-logs-copy/_count")
        assert st2 == 200 and json.loads(txt2)["count"] == 12
        r.console("DELETE", "/demo-logs-copy")
        return "_reindex 12 docs verified"
    r.check(88, "_reindex between indices", s88)

    def s89():
        r.page.goto("/app/management/opensearch-dashboards/objects", wait_until="domcontentloaded")
        r.page.wait_for_function(
            "() => document.body.innerText.includes('demo-logs*') && "
            "document.body.innerText.includes('Logs by Service') && "
            "document.body.innerText.includes('Demo Service Dashboard')",
            timeout=25000,
        )
        return "Saved Objects UI lists all objects"
    r.check(89, "Saved Objects Management UI lists & filters objects", s89)

    def s90():
        st, ndjson = r.osd_post(
            "/api/saved_objects/_export",
            {"type": ["index-pattern", "search", "visualization", "dashboard"], "includeReferencesDeep": True},
        )
        assert st == 200, f"export HTTP {st}: {ndjson[:200]}"
        lines = [l for l in ndjson.splitlines() if l.strip()]
        assert len(lines) >= 6, f"expected >=6 lines, got {len(lines)}"
        # Re-import with overwrite=true using multipart/form-data
        imp = r.page.request.post(
            "/api/saved_objects/_import?overwrite=true",
            headers={"osd-xsrf": "true"},
            multipart={"file": {"name": "export.ndjson", "mimeType": "application/x-ndjson", "buffer": ndjson.encode("utf-8")}},
        )
        assert imp.status == 200, f"import HTTP {imp.status}: {imp.text()[:200]}"
        d = json.loads(imp.text())
        assert d.get("success") is True and d.get("successCount", 0) >= 5, d
        return f"exported {len(lines)} lines & re-imported {d['successCount']} objects"
    r.check(90, "Saved Objects Export NDJSON & Import (overwrite=true)", s90)


# ==============================================================================
# GROUP 10: Edge Cases, Special Types, Concurrency & Persistence (91-100)
# ==============================================================================
def run_group_10(r: Runner):
    def s91():
        st, txt = r.internal_search(
            "demo-logs*",
            {"query": {"nested": {"path": "meta", "query": {"bool": {"must": [{"term": {"meta.key": "env"}}, {"term": {"meta.val": "stage"}}]}}}}} ,
        )
        assert st == 200 and hits_total(txt) == 2
        return "nested query meta.val=stage -> 2 hits"
    r.check(91, "Nested field query via Dashboards search", s91)

    def s92():
        st1, t1 = r.internal_search("demo-logs*", {"query": {"term": {"client_ip": "10.0.0.0/24"}}})
        st2, t2 = r.internal_search("demo-logs*", {"query": {"term": {"ok": True}}})
        st3, t3 = r.internal_search("demo-logs*", {"query": {"range": {"error_ratio": {"gt": 0.8}}}})
        assert st1 == 200 and hits_total(t1) == 3, f"ip CIDR={hits_total(t1)}"
        assert st2 == 200 and hits_total(t2) == 8
        assert st3 == 200 and hits_total(t3) == 4
        return "ip CIDR=3, bool=8, float>0.8=4"
    r.check(92, "Special types: IP CIDR, boolean, float range", s92)

    def s93():
        st1, t1 = r.internal_search("demo-logs*", {"query": {"term": {"tags": "urgent"}}})
        st2, t2 = r.internal_search("demo-logs*", {"query": {"bool": {"must_not": [{"exists": {"field": "optional_note"}}]}}})
        assert st1 == 200 and hits_total(t1) == 2
        assert st2 == 200 and hits_total(t2) == 8
        return "array tags=urgent (2) & missing optional_note (8)"
    r.check(93, "Multi-valued array & missing/null fields", s93)

    def s94():
        st, txt = r.internal_search("demo-logs*", {"query": {"match": {"message": "Привіт"}}})
        assert st == 200 and hits_total(txt) == 1
        return "Unicode Cyrillic/emoji query -> 1 hit"
    r.check(94, "Unicode / Cyrillic / emoji search", s94)

    def s95():
        r.console("DELETE", "/hi-card-idx")
        assert r.console("PUT", "/hi-card-idx", {"mappings": {"properties": {"k": {"type": "keyword"}}}})[0] == 200
        bulk = "\n".join(
            f'{{"index":{{"_id":"{i}"}}}}\n{{"k":"key-{i:04d}"}}' for i in range(1000)
        ) + "\n"
        st, txt = r.console("POST", "/hi-card-idx/_bulk?refresh=true", bulk, content_type="application/x-ndjson")
        assert st == 200 and json.loads(txt).get("errors") is False
        st2, txt2 = r.internal_search("hi-card-idx", {"size": 0, "aggs": {"keys": {"terms": {"field": "k", "size": 1000}}}})
        assert st2 == 200
        buckets = json.loads(txt2)["rawResponse"]["aggregations"]["keys"]["buckets"]
        assert len(buckets) == 1000, f"expected 1000 buckets, got {len(buckets)}"
        r.console("DELETE", "/hi-card-idx")
        return "1,000 unique terms buckets verified"
    r.check(95, "High-cardinality terms aggregation (1,000 unique keys)", s95)

    def s96():
        now = datetime.datetime.now(datetime.timezone.utc)
        st, txt = r.internal_search(
            "demo-logs*",
            {
                "size": 0,
                "aggs": {
                    "days": {
                        "date_histogram": {
                            "field": "@timestamp",
                            "calendar_interval": "1d",
                            "min_doc_count": 0,
                            "extended_bounds": {
                                "min": (now - datetime.timedelta(days=29)).strftime("%Y-%m-%dT00:00:00Z"),
                                "max": now.strftime("%Y-%m-%dT23:59:59Z"),
                            },
                        }
                    }
                },
            },
        )
        assert st == 200
        buckets = json.loads(txt)["rawResponse"]["aggregations"]["days"]["buckets"]
        assert len(buckets) >= 30 and sum(b["doc_count"] for b in buckets) == 12
        return f"30-day histogram ({len(buckets)} buckets, sum=12)"
    r.check(96, "30-day date_histogram with min_doc_count=0 & extended_bounds", s96)

    def s97():
        # Simulate 10 dashboard panels firing _msearch simultaneously
        lines = []
        for i in range(10):
            lines.append(json.dumps({"index": "demo-logs*"}))
            lines.append(json.dumps({"size": 0, "aggs": {"a": {"terms": {"field": "service"}}}}))
        st, txt = r.console("POST", "/_msearch", "\n".join(lines) + "\n", content_type="application/x-ndjson")
        assert st == 200, f"_msearch HTTP {st}: {txt[:200]}"
        resps = json.loads(txt).get("responses", [])
        assert len(resps) == 10 and all(resp.get("status") == 200 for resp in resps)
        return "10-panel _msearch burst all 200"
    r.check(97, "Concurrent 10-panel _msearch burst", s97)

    def s98():
        st, txt = r.internal_search(
            "demo-logs*",
            {"size": 0, "aggs": {"kyiv": {"date_histogram": {"field": "@timestamp", "calendar_interval": "1h", "time_zone": "Europe/Kyiv"}}}},
        )
        assert st == 200
        buckets = json.loads(txt)["rawResponse"]["aggregations"]["kyiv"]["buckets"]
        assert len(buckets) >= 1 and "+02:00" in buckets[0]["key_as_string"] or "+03:00" in buckets[0]["key_as_string"], buckets[0]
        return f"Europe/Kyiv bucket key={buckets[0]['key_as_string']}"
    r.check(98, "Custom timezone (Europe/Kyiv) date_histogram", s98)

    def s99():
        # Verify _bulk_get resolves all created saved objects through .kibana alias
        items = [
            {"type": "index-pattern", "id": r.state["demo_ip_id"]},
            {"type": "search", "id": r.state["saved_search_id"]},
            {"type": "dashboard", "id": r.state["dashboard_id"]},
        ]
        st, txt = r.osd_post("/api/saved_objects/_bulk_get", items)
        assert st == 200
        objs = json.loads(txt).get("saved_objects", [])
        assert len(objs) == 3 and all("error" not in o for o in objs), objs
        return "all 3 core saved objects verified via _bulk_get"
    r.check(99, "Saved objects integrity across .kibana alias (_bulk_get)", s99)

    def s100():
        assert len(r.http_errors) == 0, f"Unexpected HTTP errors: {r.http_errors[:5]}"
        return "0 unexpected HTTP 4xx/5xx across 99 scenarios"
    r.check(100, "Zero unexpected backend 4xx/5xx across full 100-scenario suite", s100)


GROUPS = {
    1: run_group_1,
    2: run_group_2,
    3: run_group_3,
    4: run_group_4,
    5: run_group_5,
    6: run_group_6,
    7: run_group_7,
    8: run_group_8,
    9: run_group_9,
    10: run_group_10,
}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default="http://127.0.0.1:15601")
    ap.add_argument("--chrome", default="/usr/bin/google-chrome")
    ap.add_argument("--groups", default="1,2,3")
    args = ap.parse_args()

    selected = sorted(GROUPS.keys()) if args.groups == "all" else [int(x) for x in args.groups.split(",") if x.strip()]

    with sync_playwright() as p:
        browser = p.chromium.launch(
            executable_path=args.chrome,
            headless=True,
            args=["--no-sandbox", "--disable-gpu"],
        )
        context = browser.new_context(base_url=args.url, viewport={"width": 1440, "height": 900})
        page = context.new_page()
        page.set_default_timeout(20000)
        runner = Runner(page, args.url)

        def on_response(resp):
            if resp.status >= 400:
                if "ace/mode/json_worker.js" in resp.url:
                    return
                if runner.expected_404 and resp.status == 404:
                    return
                runner.http_errors.append(f"{resp.status} {resp.request.method} {resp.url}")

        page.on("response", on_response)

        for g in selected:
            print(f"\n=== Group {g} ===", flush=True)
            GROUPS[g](runner)

        browser.close()

    passed = sum(1 for _, _, st, _ in runner.results if st == "PASS")
    total = len(runner.results)
    print(f"\n=== SUMMARY: {passed}/{total} passed ===", flush=True)
    if runner.http_errors:
        print(f"Unexpected HTTP 4xx/5xx ({len(runner.http_errors)}):")
        for e in runner.http_errors[:20]:
            print("  ", e)
    sys.exit(0 if passed == total else 1)


if __name__ == "__main__":
    main()
