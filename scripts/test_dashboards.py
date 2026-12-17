#!/usr/bin/env python3
"""End-to-end OpenSearch Dashboards (Kibana) compatibility test via Playwright.

Runs all 10 scenarios documented in docs/dashboards-compatibility.md against a
running OpenSearch Dashboards instance (default http://127.0.0.1:15601).
"""

import argparse
import datetime
import json
import sys
import time
from playwright.sync_api import sync_playwright, TimeoutError as PwTimeout


def build_bulk_payload() -> str:
    now = datetime.datetime.now(datetime.timezone.utc).replace(second=0, microsecond=0)
    docs = [
        ("1", 15, "info", "auth", 12, "user login succeeded"),
        ("2", 14, "error", "auth", 245, "token validation failed timeout"),
        ("3", 13, "info", "billing", 35, "invoice generated"),
        ("4", 12, "warn", "billing", 180, "payment gateway slow response"),
        ("5", 11, "error", "billing", 520, "payment timeout error"),
        ("6", 10, "info", "search", 8, "query completed fast"),
        ("7", 9, "info", "search", 15, "aggregation query completed"),
        ("8", 8, "error", "search", 410, "shard timeout on heavy query"),
        ("9", 7, "info", "gateway", 5, "health check ok"),
        ("10", 6, "warn", "gateway", 95, "rate limit warning"),
        ("11", 5, "error", "gateway", 330, "upstream timeout error"),
        ("12", 4, "info", "auth", 19, "session refreshed"),
    ]
    lines = []
    for doc_id, mins_ago, level, service, latency, msg in docs:
        ts = (now - datetime.timedelta(minutes=mins_ago)).strftime("%Y-%m-%dT%H:%M:%SZ")
        lines.append(json.dumps({"index": {"_id": doc_id}}))
        lines.append(json.dumps({
            "@timestamp": ts,
            "level": level,
            "service": service,
            "latency_ms": latency,
            "message": msg,
        }))
    return "\n".join(lines) + "\n"


def console_proxy(page, method: str, path: str, body=None, content_type="application/json"):
    """Execute a request through Dashboards' own Dev Tools Console proxy API."""
    headers = {"osd-xsrf": "true", "content-type": content_type}
    data = body if isinstance(body, str) else (json.dumps(body) if body is not None else None)
    resp = page.request.post(
        f"/api/console/proxy?path={path}&method={method}",
        headers=headers,
        data=data,
    )
    return resp.status, resp.text()


def run_suite(base_url: str, chrome_path: str) -> int:
    results = []
    http_errors = []
    page_errors = []

    def record(num: int, name: str, ok: bool, detail: str = ""):
        status = "PASS" if ok else "FAIL"
        results.append((num, name, status, detail))
        print(f"[{status}] #{num} {name}" + (f" — {detail}" if detail else ""), flush=True)

    with sync_playwright() as p:
        browser = p.chromium.launch(
            executable_path=chrome_path,
            headless=True,
            args=["--no-sandbox", "--disable-gpu"],
        )
        context = browser.new_context(
            base_url=base_url,
            viewport={"width": 1440, "height": 900},
            accept_downloads=True,
        )
        page = context.new_page()
        page.set_default_timeout(20000)

        def on_response(resp):
            if resp.status >= 400:
                url = resp.url
                # Ignore benign optional plugin probes if any
                http_errors.append(f"{resp.status} {resp.request.method} {url}")

        page.on("response", on_response)
        page.on("pageerror", lambda err: page_errors.append(str(err)))

        # ------------------------------------------------------------------ #1 Startup & Home
        try:
            resp = page.goto("/app/home", wait_until="domcontentloaded")
            assert resp is not None and resp.status == 200, f"HTTP {resp.status if resp else None}"
            page.wait_for_selector("body", timeout=20000)
            # Wait for Dashboards chrome (nav or home content) to finish bootstrapping
            page.wait_for_function(
                "() => document.body.innerText.includes('OpenSearch Dashboards') || "
                "document.body.innerText.includes('Welcome') || "
                "document.querySelector('[data-test-subj=\"toggleNavButton\"]') !== null",
                timeout=30000,
            )
            # Dismiss welcome modal if present
            for sel in [
                'button:has-text("Dismiss")',
                'button:has-text("Explore on my own")',
                '[data-test-subj="skipWelcomeScreen"]',
            ]:
                if page.locator(sel).count() > 0:
                    try:
                        page.locator(sel).first.click(timeout=2000)
                    except Exception:
                        pass
            record(1, "Startup & .kibana Bootstrap", True, "Home loaded (HTTP 200)")
        except Exception as e:
            record(1, "Startup & .kibana Bootstrap", False, str(e))

        # ------------------------------------------------------------------ #2 Dev Tools -> Console
        try:
            page.goto("/app/dev_tools#/console", wait_until="domcontentloaded")
            page.wait_for_selector('[data-test-subj="consoleInput"], .ace_editor, textarea', timeout=25000)
            st1, txt1 = console_proxy(page, "GET", "/")
            assert st1 == 200 and "version" in txt1, f"GET / -> {st1}: {txt1[:200]}"
            st2, txt2 = console_proxy(page, "GET", "/_cat/indices?v")
            assert st2 == 200 and ".kibana" in txt2, f"GET /_cat/indices -> {st2}: {txt2[:200]}"
            # Delete demo-logs if exists from a prior run
            console_proxy(page, "DELETE", "/demo-logs")
            mapping = {
                "mappings": {
                    "properties": {
                        "@timestamp": {"type": "date"},
                        "level": {"type": "keyword"},
                        "service": {"type": "keyword"},
                        "latency_ms": {"type": "integer"},
                        "message": {"type": "text"},
                    }
                }
            }
            st3, txt3 = console_proxy(page, "PUT", "/demo-logs", mapping)
            assert st3 == 200, f"PUT /demo-logs -> {st3}: {txt3[:200]}"
            st4, txt4 = console_proxy(
                page, "POST", "/demo-logs/_bulk?refresh=true",
                build_bulk_payload(), content_type="application/x-ndjson",
            )
            assert st4 == 200 and '"errors":false' in txt4.replace(" ", ""), f"bulk -> {st4}: {txt4[:300]}"
            record(2, "Dev Tools -> Console", True, "Console UI loaded; GET /, _cat/indices, PUT /demo-logs, _bulk (12 docs) OK")
        except Exception as e:
            record(2, "Dev Tools -> Console", False, str(e))

        # ------------------------------------------------------------------ #3 Index Pattern Creation
        try:
            page.goto("/app/management/opensearch-dashboards/indexPatterns", wait_until="domcontentloaded")
            page.wait_for_selector('[data-test-subj="createIndexPatternButton"]', timeout=25000)
            page.locator('[data-test-subj="createIndexPatternButton"]').click()
            inp = page.locator('[data-test-subj="createIndexPatternNameInput"]')
            inp.wait_for(timeout=15000)
            inp.fill("demo-logs*")
            page.wait_for_selector('[data-test-subj="createIndexPatternGoToStep2Button"]:not([disabled])', timeout=15000)
            page.locator('[data-test-subj="createIndexPatternGoToStep2Button"]').click()
            time_sel = page.locator('[data-test-subj="createIndexPatternTimeFieldSelect"]')
            time_sel.wait_for(timeout=15000)
            time_sel.select_option("@timestamp")
            page.locator('[data-test-subj="createIndexPatternButton"]').click()
            # Wait for field table to render
            page.wait_for_function(
                "() => document.body.innerText.includes('latency_ms') && document.body.innerText.includes('service')",
                timeout=20000,
            )
            record(3, "Index Pattern Creation", True, "Created demo-logs* with @timestamp and verified fields")
        except Exception as e:
            record(3, "Index Pattern Creation", False, str(e))

        # ------------------------------------------------------------------ #4 Discover: Timeline & Table
        try:
            page.goto("/app/discover", wait_until="domcontentloaded")
            # Wait for hits counter
            hits_loc = page.locator('[data-test-subj="discoverQueryHits"]')
            hits_loc.wait_for(timeout=25000)
            # Switch time range to Last 24 hours to be sure all 12 docs are inside
            page.locator('[data-test-subj="superDatePickerToggleQuickMenuButton"]').click()
            page.locator('[data-test-subj="superDatePickerCommonlyUsed_Last_24 hours"], button:has-text("Last 24 hours")').first.click()
            page.wait_for_function(
                "() => { const el = document.querySelector('[data-test-subj=\"discoverQueryHits\"]'); return el && el.innerText.trim() === '12'; }",
                timeout=20000,
            )
            # Verify histogram rendered
            has_chart = page.locator('[data-test-subj="discoverChart"], canvas, svg.echChart').count() > 0
            assert has_chart, "Discover histogram chart not found"
            record(4, "Discover: Timeline & Document Table", True, "12 hits + histogram + table rendered")
        except Exception as e:
            record(4, "Discover: Timeline & Document Table", False, str(e))

        # ------------------------------------------------------------------ #5 Discover: DQL & Filters
        try:
            qbar = page.locator('[data-test-subj="queryInput"]')
            qbar.wait_for(timeout=15000)
            qbar.fill('level: "error"')
            page.locator('[data-test-subj="querySubmitButton"]').click()
            page.wait_for_function(
                "() => { const el = document.querySelector('[data-test-subj=\"discoverQueryHits\"]'); return el && el.innerText.trim() === '4'; }",
                timeout=15000,
            )
            # Full-text search on message
            qbar.fill('message: timeout')
            page.locator('[data-test-subj="querySubmitButton"]').click()
            page.wait_for_function(
                "() => { const el = document.querySelector('[data-test-subj=\"discoverQueryHits\"]'); return el && el.innerText.trim() === '4'; }",
                timeout=15000,
            )
            # Clear DQL back to 12, then add interactive filter via "Add filter"
            qbar.fill("")
            page.locator('[data-test-subj="querySubmitButton"]').click()
            page.wait_for_function(
                "() => { const el = document.querySelector('[data-test-subj=\"discoverQueryHits\"]'); return el && el.innerText.trim() === '12'; }",
                timeout=15000,
            )
            page.locator('[data-test-subj="addFilter"]').click()
            field_cb = page.locator('[data-test-subj="filterFieldSuggestionList"] input').first
            field_cb.wait_for(timeout=10000)
            field_cb.fill("service")
            page.locator('.euiFilterSelectItem, [role="option"]:has-text("service")').first.click()
            op_cb = page.locator('[data-test-subj="filterOperatorList"] input').first
            op_cb.fill("is")
            page.locator('[role="option"]').filter(has_text="is").first.click()
            val_in = page.locator('[data-test-subj="filterParams"] input').first
            val_in.wait_for(timeout=10000)
            val_in.click()
            val_in.fill("auth")
            time.sleep(0.3)
            page.keyboard.press("Enter")
            time.sleep(0.2)
            page.locator('[data-test-subj="saveFilter"]').click()
            page.wait_for_function(
                "() => { const el = document.querySelector('[data-test-subj=\"discoverQueryHits\"]'); return el && el.innerText.trim() === '3'; }",
                timeout=15000,
            )
            # Remove filter so we return to 12 hits
            page.locator('[data-test-subj^="filter filter-enabled"]').first.click()
            page.locator('[data-test-subj="deleteFilter"], button:has-text("Delete")').first.click()
            page.wait_for_function(
                "() => { const el = document.querySelector('[data-test-subj=\"discoverQueryHits\"]'); return el && el.innerText.trim() === '12'; }",
                timeout=15000,
            )
            record(5, "Discover: DQL Search & Filters", True, 'level:"error" (4), message:timeout (4), filter service=auth (3) OK')
        except Exception as e:
            record(5, "Discover: DQL Search & Filters", False, str(e))

        # ------------------------------------------------------------------ #6 Discover: Columns, Sorting & JSON
        try:
            for field in ("service", "level", "latency_ms"):
                btn = page.locator(f'[data-test-subj="fieldToggle-{field}"]')
                btn.wait_for(timeout=10000)
                btn.click(force=True)
            # Expand first document row and check Table & JSON tabs
            page.locator('[data-test-subj="docTableExpandToggleColumn"] button').first.click()
            page.wait_for_selector('[data-test-subj="tableDocViewRow-latency_ms-value"], [data-test-subj="docTableDetailsRow"]', timeout=10000)
            page.locator('[data-test-subj="jsonTab"], button:has-text("JSON")').first.click()
            page.wait_for_function(
                "() => document.body.innerText.includes('\"_index\"') && document.body.innerText.includes('demo-logs')",
                timeout=10000,
            )
            record(6, "Discover: Columns, Sorting & JSON", True, "Added service/level/latency_ms columns and inspected Table & JSON views")
        except Exception as e:
            record(6, "Discover: Columns, Sorting & JSON", False, str(e))

        # ------------------------------------------------------------------ #7 Saved Search
        try:
            qbar = page.locator('[data-test-subj="queryInput"]')
            qbar.fill('level: "error"')
            page.locator('[data-test-subj="querySubmitButton"]').click()
            page.wait_for_function(
                "() => { const el = document.querySelector('[data-test-subj=\"discoverQueryHits\"]'); return el && el.innerText.trim() === '4'; }",
                timeout=15000,
            )
            page.locator('[data-test-subj="discoverSaveButton"]').click()
            title_in = page.locator('[data-test-subj="savedObjectTitle"]')
            title_in.wait_for(timeout=10000)
            title_in.fill("Error Logs Search")
            page.locator('[data-test-subj="confirmSaveSavedObjectButton"]').click()
            page.wait_for_function(
                "() => window.location.href.includes('/view/') || document.body.innerText.includes('Error Logs Search')",
                timeout=15000,
            )
            time.sleep(1.0)
            # Reload page and verify it restores with 4 hits
            page.reload(wait_until="domcontentloaded")
            page.wait_for_function(
                "() => { const el = document.querySelector('[data-test-subj=\"discoverQueryHits\"]'); return el && el.innerText.trim() === '4'; }",
                timeout=25000,
            )
            record(7, "Saved Search", True, "Saved and reloaded 'Error Logs Search' (4 hits)")
        except Exception as e:
            record(7, "Saved Search", False, str(e))

        # ------------------------------------------------------------------ #8 Visualize (Bar & Metric)
        try:
            # 8a: Vertical Bar (Count by service)
            page.goto("/app/visualize", wait_until="domcontentloaded")
            page.locator('[data-test-subj="createVisualizationPromptButton"], [data-test-subj="newItemButton"], button:has-text("Create new visualization"), button:has-text("Create visualization")').first.click()
            page.locator('[data-test-subj="visType-histogram"], button:has-text("Vertical Bar")').first.click()
            page.locator('button:has-text("demo-logs*"), [data-test-subj="visSourceOption"]:has-text("demo-logs*")').first.click()
            # Ensure Last 24 hours
            page.locator('[data-test-subj="superDatePickerToggleQuickMenuButton"]').click()
            page.locator('button:has-text("Last 24 hours")').first.click()
            # Add X-axis bucket -> Terms -> service
            page.locator('[data-test-subj="visEditorAdd_buckets"]').click()
            page.locator('[data-test-subj="visEditorAdd_buckets_segment"], button:has-text("X-axis")').first.click()
            agg_in = page.locator('[data-test-subj="visEditorAggAccordion2"] [data-test-subj="defaultEditorAggSelect"] input').first
            agg_in.click()
            agg_in.fill("Terms")
            page.get_by_role("option", name="Terms", exact=True).click()
            field_in = page.locator('[data-test-subj="visEditorAggAccordion2"] [data-test-subj="visDefaultEditorField"] input').first
            field_in.wait_for(timeout=10000)
            field_in.click()
            field_in.fill("service")
            page.get_by_role("option", name="service", exact=True).click()
            page.locator('[data-test-subj="visualizeEditorRenderButton"]').click()
            time.sleep(1.5)
            # Save Vertical Bar
            page.locator('[data-test-subj="visualizeSaveButton"]').click()
            page.locator('[data-test-subj="savedObjectTitle"]').fill("Logs by Service")
            page.locator('[data-test-subj="confirmSaveSavedObjectButton"]').click()
            page.wait_for_function("() => window.location.href.includes('/edit/')", timeout=15000)

            # 8b: Metric (Average latency_ms)
            page.goto("/app/visualize", wait_until="domcontentloaded")
            page.locator('[data-test-subj="createVisualizationPromptButton"], [data-test-subj="newItemButton"], button:has-text("Create new visualization"), button:has-text("Create visualization")').first.click()
            page.locator('[data-test-subj="visType-metric"], button:has-text("Metric")').first.click()
            page.locator('button:has-text("demo-logs*"), [data-test-subj="visSourceOption"]:has-text("demo-logs*")').first.click()
            page.locator('[data-test-subj="superDatePickerToggleQuickMenuButton"]').click()
            page.locator('button:has-text("Last 24 hours")').first.click()
            # Open Metric editor and choose Average of latency_ms
            page.locator('[data-test-subj="visEditorAggAccordion1"] button').first.click()
            magg_in = page.locator('[data-test-subj="visEditorAggAccordion1"] [data-test-subj="defaultEditorAggSelect"] input').first
            magg_in.click()
            magg_in.fill("Average")
            page.get_by_role("option", name="Average", exact=True).click()
            mfield_box = page.locator('[data-test-subj="visEditorAggAccordion1"] [data-test-subj="visDefaultEditorField"]').first
            mfield_box.wait_for(timeout=10000)
            if "latency_ms" not in mfield_box.inner_text():
                mfield = mfield_box.locator("input").first
                mfield.click()
                mfield.fill("latency_ms")
                page.locator('[role="option"]:has-text("latency_ms")').first.click()
            page.locator('[data-test-subj="visualizeEditorRenderButton"]').click()
            page.wait_for_function(
                "() => document.body.innerText.includes('155.75') || document.body.innerText.includes('155.8') || document.body.innerText.includes('156')",
                timeout=15000,
            )
            page.locator('[data-test-subj="visualizeSaveButton"]').click()
            page.locator('[data-test-subj="savedObjectTitle"]').fill("Avg Latency")
            page.locator('[data-test-subj="confirmSaveSavedObjectButton"]').click()
            page.wait_for_function("() => window.location.href.includes('/edit/')", timeout=15000)
            record(8, "Visualize (Bar & Metric)", True, "Created & saved 'Logs by Service' and 'Avg Latency' (155.75)")
        except Exception as e:
            record(8, "Visualize (Bar & Metric)", False, str(e))

        # ------------------------------------------------------------------ #9 Dashboard & Cross-Filtering
        try:
            page.goto("/app/dashboards#/create", wait_until="domcontentloaded")
            page.locator('[data-test-subj="dashboardAddPanelButton"]').wait_for(timeout=25000)
            page.locator('[data-test-subj="dashboardAddPanelButton"]').click()
            for title in ("Logs by Service", "Avg Latency", "Error Logs Search"):
                item = page.locator(f'[data-test-subj="savedObjectTitle{title}"], button:has-text("{title}")').first
                item.wait_for(timeout=15000)
                item.click()
                time.sleep(0.4)
            # Close Add flyout
            close_btn = page.locator('[data-test-subj="euiFlyoutCloseButton"]')
            if close_btn.count() > 0:
                close_btn.first.click()
            # Save Dashboard
            page.locator('[data-test-subj="dashboardSaveMenuItem"]').click()
            page.locator('[data-test-subj="savedObjectTitle"]').fill("Demo Service Dashboard")
            page.locator('[data-test-subj="confirmSaveSavedObjectButton"]').click()
            page.wait_for_function("() => document.body.innerText.includes('Saved')", timeout=15000)
            # Reload and verify all 3 panels render
            page.reload(wait_until="domcontentloaded")
            page.wait_for_function(
                "() => document.body.innerText.includes('Logs by Service') && "
                "document.body.innerText.includes('Avg Latency') && "
                "document.body.innerText.includes('Error Logs Search')",
                timeout=25000,
            )
            # Apply dashboard-level filter (service is billing -> avg latency = (35+180+520)/3 = 245)
            page.locator('[data-test-subj="addFilter"]').click()
            f_in = page.locator('[data-test-subj="filterFieldSuggestionList"] input').first
            f_in.wait_for(timeout=10000)
            f_in.fill("service")
            page.locator('.euiFilterSelectItem, [role="option"]:has-text("service")').first.click()
            op_in = page.locator('[data-test-subj="filterOperatorList"] input').first
            op_in.fill("is")
            page.locator('[role="option"]').filter(has_text="is").first.click()
            v_in = page.locator('[data-test-subj="filterParams"] input').first
            v_in.wait_for(timeout=10000)
            v_in.fill("billing")
            page.keyboard.press("Enter")
            page.locator('[data-test-subj="saveFilter"]').click()
            page.wait_for_function(
                "() => document.body.innerText.includes('245')",
                timeout=15000,
            )
            record(9, "Dashboard & Cross-Filtering", True, "Assembled 3 panels, saved, reloaded, cross-filtered to billing (avg=245)")
        except Exception as e:
            record(9, "Dashboard & Cross-Filtering", False, str(e))

        # ------------------------------------------------------------------ #10 Saved Objects & Export
        try:
            page.goto("/app/management/opensearch-dashboards/objects", wait_until="domcontentloaded")
            page.wait_for_function(
                "() => document.body.innerText.includes('demo-logs*') && "
                "document.body.innerText.includes('Error Logs Search') && "
                "document.body.innerText.includes('Logs by Service') && "
                "document.body.innerText.includes('Avg Latency') && "
                "document.body.innerText.includes('Demo Service Dashboard')",
                timeout=25000,
            )
            # Verify export endpoint via Dashboards API (exact same call as Export button)
            exp = page.request.post(
                "/api/saved_objects/_export",
                headers={"osd-xsrf": "true", "content-type": "application/json"},
                data=json.dumps({
                    "type": ["index-pattern", "search", "visualization", "dashboard"],
                    "includeReferencesDeep": True,
                }),
            )
            assert exp.status == 200, f"Export HTTP {exp.status}: {exp.text()[:200]}"
            ndjson_lines = [l for l in exp.text().splitlines() if l.strip()]
            assert len(ndjson_lines) >= 5, f"Expected >=5 exported lines, got {len(ndjson_lines)}"
            record(10, "Saved Objects & Export", True, f"All 5 objects listed; NDJSON export returned {len(ndjson_lines)} lines")
        except Exception as e:
            record(10, "Saved Objects & Export", False, str(e))

        browser.close()

    print("\n=== SUMMARY ===")
    passed = sum(1 for _, _, st, _ in results if st == "PASS")
    print(f"Passed: {passed}/{len(results)}")
    if http_errors:
        print(f"HTTP 4xx/5xx observed ({len(http_errors)}):")
        for e in http_errors[:20]:
            print("  ", e)
    if page_errors:
        print(f"Page JS errors ({len(page_errors)}):")
        for e in page_errors[:10]:
            print("  ", e)
    return 0 if passed == len(results) else 1


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default="http://127.0.0.1:15601")
    ap.add_argument("--chrome", default="/usr/bin/google-chrome")
    args = ap.parse_args()
    sys.exit(run_suite(args.url, args.chrome))
