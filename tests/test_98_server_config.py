"""Native integration checks using one fresh process per configuration."""

import contextlib
import hashlib
import http.client
import json
import os
import shutil
import socket
import ssl
import subprocess
import sys
import time

import httpx
import pytest


BINARY = os.getenv("SLOP_TEST_BINARY")
pytestmark = [pytest.mark.server_config, pytest.mark.skipif(not BINARY, reason="SLOP_TEST_BINARY is not set")]


@pytest.fixture(autouse=True, scope="session")
def wait_for_cluster():
    # Each test starts its own process with a separate data directory.
    pass


@contextlib.contextmanager
def server(data_dir, *, exit_code=0, restore_signals=True, **config):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    env = {key: value for key, value in os.environ.items() if not key.startswith("SLOP_")}
    env.update(HOST="127.0.0.1", PORT=str(port), SLOP_DATA_DIR=str(data_dir), **config)
    log = data_dir.parent / f"server-{port}.log"
    with log.open("wb") as output, subprocess.Popen(
        [BINARY], env=env, stdout=output, stderr=output, restore_signals=restore_signals
    ) as process:
        try:
            deadline = time.monotonic() + 20
            while process.poll() is None and time.monotonic() < deadline:
                try:
                    with socket.create_connection(("127.0.0.1", port), timeout=0.25):
                        break
                except OSError:
                    time.sleep(0.05)
            else:
                pytest.fail(log.read_text())
            yield port
        finally:
            process.terminate()
            try:
                process.wait(timeout=20)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
                pytest.fail(f"server did not shut down\n{log.read_text()}")
            assert process.returncode == exit_code, log.read_text()


@pytest.fixture(scope="module")
def certificates(tmp_path_factory):
    path = tmp_path_factory.mktemp("certificates")

    def openssl(*args):
        subprocess.run(["openssl", *args], cwd=path, check=True, capture_output=True)

    openssl("req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1", "-subj", "/CN=test-ca",
            "-addext", "basicConstraints=critical,CA:TRUE", "-addext", "keyUsage=critical,keyCertSign,cRLSign",
            "-keyout", "ca.key", "-out", "ca.pem")
    for name, extensions in [("server", "subjectAltName=IP:127.0.0.1\nextendedKeyUsage=serverAuth\n"),
                             ("client", "extendedKeyUsage=clientAuth\n")]:
        (path / "ext").write_text(extensions)
        openssl("req", "-new", "-newkey", "rsa:2048", "-nodes", "-subj", f"/CN={name}",
                "-keyout", f"{name}.key", "-out", f"{name}.csr")
        openssl("x509", "-req", "-in", f"{name}.csr", "-CA", "ca.pem", "-CAkey", "ca.key",
                "-CAcreateserial", "-extfile", "ext", "-days", "1", "-out", f"{name}.pem")
    return path


@pytest.mark.parametrize("mutual", [False, True], ids=["tls", "mutual-tls"])
def test_https(tmp_path, certificates, mutual):
    ca = str(certificates / "ca.pem")
    config = {"SLOP_TLS_CERT_FILE": str(certificates / "server.pem"),
              "SLOP_TLS_KEY_FILE": str(certificates / "server.key")}
    if mutual:
        config["SLOP_TLS_CLIENT_CA_FILE"] = ca
    with server(tmp_path / "data", **config) as port:
        url = f"https://127.0.0.1:{port}"
        if mutual:
            with pytest.raises(httpx.TransportError):
                httpx.get(url, verify=ssl.create_default_context(cafile=ca), trust_env=False)
        ctx = ssl.create_default_context(cafile=ca)
        if mutual:
            ctx.load_cert_chain(certificates / "client.pem", certificates / "client.key")
        r = httpx.get(url, verify=ctx, trust_env=False)
        assert r.status_code == 200, r.text
        assert r.json()["version"]["number"] == "3.9.0"


def test_incomplete_tls_config_refuses_to_start(tmp_path):
    data = tmp_path / "data"
    env = {key: value for key, value in os.environ.items() if not key.startswith("SLOP_")}
    env.update(SLOP_TLS_CERT_FILE=str(tmp_path / "unused.pem"), SLOP_DATA_DIR=str(data))
    result = subprocess.run([BINARY], env=env, capture_output=True, text=True, timeout=10)
    assert result.returncode != 0
    assert "SLOP_TLS_KEY_FILE" in result.stderr
    assert not data.exists()


def auth_user(password, roles, **extra):
    salt = os.urandom(16)
    digest = hashlib.pbkdf2_hmac("sha256", password.encode(), salt, 600_000)
    return {"salt": salt.hex(), "hash": digest.hex(), "roles": roles, **extra}

def test_basic_auth_authorizes_cluster_and_document_reads(tmp_path, certificates):
    auth_file = tmp_path / "users.json"
    auth_file.write_text(json.dumps({
        "roles": {"support": {"cluster_monitor": True, "read_documents": ["allowed-*"]}},
        "users": {"admin": auth_user("admin password", ["all_access"]),
                  "support": auth_user("support password", ["support"])},
    }))
    with server(tmp_path / "data", SLOP_AUTH_FILE=str(auth_file),
                SLOP_TLS_CERT_FILE=str(certificates / "server.pem"),
                SLOP_TLS_KEY_FILE=str(certificates / "server.key")) as port:
        ctx = ssl.create_default_context(cafile=str(certificates / "ca.pem"))
        with httpx.Client(base_url=f"https://127.0.0.1:{port}", verify=ctx, trust_env=False) as client:
            for auth in (None, ("support", "bad"), ("missing", "bad")):
                r = client.get("/", auth=auth)
                assert r.status_code == 401 and r.text == "Unauthorized"
                assert r.headers["WWW-Authenticate"] == 'Basic realm="OpenSearch Security"'

            admin = ("admin", "admin password")
            support = ("support", "support password")
            for index in ("allowed-1", "private-1"):
                r = client.put(f"/{index}/_doc/1", auth=admin, json={"value": index})
                assert r.status_code == 201, r.text

            assert client.get("/_cluster/health", auth=support).status_code == 200
            r = client.get("/allowed-1/_doc/1", auth=support)
            assert r.status_code == 200 and r.json()["_source"] == {"value": "allowed-1"}
            for method, path in [("GET", "/private-1/_source/1"), ("GET", "/allowed-*/_doc/1"),
                                 ("DELETE", "/allowed-1/_doc/1"), ("GET", "/allowed-1/_search")]:
                r = client.request(method, path, auth=support)
                assert r.status_code == 403, r.text
                assert r.json()["error"]["type"] == "security_exception"
            r = client.get("/_plugins/_security/authinfo", auth=support)
            assert r.status_code == 200, r.text
            assert (r.json()["user_name"], r.json()["roles"]) == ("support", ["support"])


def test_scoped_pit_scroll_templates_wrapper_percolate_and_by_query(tmp_path, certificates):
    import base64

    auth_file = tmp_path / "users.json"
    auth_file.write_text(json.dumps({
        "roles": {
            "analyst": {"search_indices": ["logs-allowed", "perc-allowed"], "read_documents": ["lookup-visible"]},
            "writer_only": {"write_documents": ["logs-allowed"]},
            "editor": {"search_indices": ["logs-allowed"], "write_documents": ["logs-allowed"],
                       "read_documents": ["lookup-visible"]},
        },
        "users": {
            "admin": auth_user("admin password", ["all_access"]),
            "analyst": auth_user("analyst password", ["analyst"], backend_roles=["team-a"],
                                 attributes={"dept": "eng", "level": "3"}, tenants={"global_tenant": True}),
            "writer_only": auth_user("writer password", ["writer_only"]),
            "editor": auth_user("editor password", ["editor"]),
        },
    }))
    ctx = ssl.create_default_context(cafile=str(certificates / "ca.pem"))
    admin = ("admin", "admin password")
    analyst = ("analyst", "analyst password")
    writer_only = ("writer_only", "writer password")
    editor = ("editor", "editor password")
    with server(tmp_path / "data", SLOP_AUTH_FILE=str(auth_file),
                SLOP_TLS_CERT_FILE=str(certificates / "server.pem"),
                SLOP_TLS_KEY_FILE=str(certificates / "server.key")) as port, httpx.Client(
        base_url=f"https://127.0.0.1:{port}", verify=ctx, trust_env=False
    ) as client:
        # Richer authinfo fields
        r = client.get("/_plugins/_security/authinfo", auth=analyst, headers={"securitytenant": "global_tenant"})
        assert r.status_code == 200, r.text
        info = r.json()
        assert info["user_name"] == "analyst"
        assert info["backend_roles"] == ["team-a"]
        assert info["custom_attribute_names"] == ["dept", "level"]
        assert info["tenants"] == {"global_tenant": True}
        assert info["user_requested_tenant"] == "global_tenant"
        assert "requestedTenant=global_tenant" in info["user"]

        for name in ("logs-allowed", "logs-private"):
            assert client.put(f"/{name}", auth=admin, json={"mappings": {"properties": {"tag": {"type": "keyword"}}}}).status_code == 200
            for i in ("1", "2"):
                assert client.put(f"/{name}/_doc/{i}?refresh=true", auth=admin, json={"tag": "red"}).status_code == 201
        for name in ("lookup-visible", "lookup-private"):
            assert client.put(f"/{name}/_doc/1?refresh=true", auth=admin, json={"tags": ["red"]}).status_code == 201

        # PIT: create, search, delete on allowed; denied on private
        r = client.post("/logs-allowed/_search/point_in_time?keep_alive=1m", auth=analyst)
        assert r.status_code == 200, r.text
        allowed_pit = r.json()["pit_id"]
        assert client.post("/logs-private/_search/point_in_time?keep_alive=1m", auth=analyst).status_code == 403
        r = client.post("/_search", auth=analyst, json={"pit": {"id": allowed_pit, "keep_alive": "1m"}})
        assert r.status_code == 200 and len(r.json()["hits"]["hits"]) == 2, r.text
        assert client.request("DELETE", "/_search/point_in_time", auth=analyst, json={"pit_id": [allowed_pit]}).status_code == 200

        private_pit = client.post("/logs-private/_search/point_in_time?keep_alive=1m", auth=admin).json()["pit_id"]
        assert client.post("/_search", auth=analyst, json={"pit": {"id": private_pit}}).status_code == 403
        assert client.request("DELETE", "/_search/point_in_time", auth=analyst, json={"pit_id": [private_pit]}).status_code == 403

        # Scroll: start, continue, clear on allowed; denied on private scroll
        r = client.post("/logs-allowed/_search?scroll=1m", auth=analyst, json={"size": 1})
        assert r.status_code == 200, r.text
        allowed_scroll = r.json()["_scroll_id"]
        r = client.post("/_search/scroll", auth=analyst, json={"scroll": "1m", "scroll_id": allowed_scroll})
        assert r.status_code == 200 and len(r.json()["hits"]["hits"]) == 1, r.text
        assert client.request("DELETE", "/_search/scroll", auth=analyst, json={"scroll_id": [allowed_scroll]}).status_code == 200

        private_scroll = client.post("/logs-private/_search?scroll=1m", auth=admin, json={"size": 1}).json()["_scroll_id"]
        assert client.post("/_search/scroll", auth=analyst, json={"scroll": "1m", "scroll_id": private_scroll}).status_code == 403
        assert client.request("DELETE", "/_search/scroll", auth=analyst, json={"scroll_id": [private_scroll]}).status_code == 403

        # Search templates and msearch/template
        r = client.post("/logs-allowed/_search/template", auth=analyst, json={
            "source": '{"query":{"term":{"tag":"{{t}}"}}}', "params": {"t": "red"},
        })
        assert r.status_code == 200 and len(r.json()["hits"]["hits"]) == 2, r.text
        assert client.post("/logs-private/_search/template", auth=analyst, json={
            "source": '{"query":{"match_all":{}}}',
        }).status_code == 403
        r = client.post("/_msearch/template", auth=analyst, headers={"Content-Type": "application/x-ndjson"}, content=(
            '{"index":"logs-allowed"}\n{"source":"{\\"query\\":{\\"match_all\\":{}}}"}\n'
            '{"index":"logs-private"}\n{"source":"{\\"query\\":{\\"match_all\\":{}}}"}\n'
        ))
        assert r.status_code == 200, r.text
        first, second = r.json()["responses"]
        assert first["status"] == 200 and second["status"] == 403

        # Wrapper query: allowed vs private lookup
        ok_wrapped = base64.b64encode(json.dumps({"terms": {"tag": {"index": "lookup-visible", "id": "1", "path": "tags"}}}).encode()).decode()
        bad_wrapped = base64.b64encode(json.dumps({"terms": {"tag": {"index": "lookup-private", "id": "1", "path": "tags"}}}).encode()).decode()
        r = client.post("/logs-allowed/_search", auth=analyst, json={"query": {"wrapper": {"query": ok_wrapped}}})
        assert r.status_code == 200 and len(r.json()["hits"]["hits"]) == 2, r.text
        assert client.post("/logs-allowed/_search", auth=analyst, json={"query": {"wrapper": {"query": bad_wrapped}}}).status_code == 403

        # Percolate: allowed stored query vs stored query with private lookup
        assert client.put("/perc-allowed", auth=admin, json={"mappings": {"properties": {
            "query": {"type": "percolator"}, "tag": {"type": "keyword"},
        }}}).status_code == 200
        assert client.put("/perc-allowed/_doc/ok?refresh=true", auth=admin, json={
            "query": {"term": {"tag": "red"}},
        }).status_code == 201
        r = client.post("/perc-allowed/_search", auth=analyst, json={
            "query": {"percolate": {"field": "query", "document": {"tag": "red"}}},
        })
        assert r.status_code == 200 and len(r.json()["hits"]["hits"]) == 1, r.text
        assert client.post("/perc-allowed/_search", auth=analyst, json={
            "query": {"percolate": {"field": "query", "index": "lookup-private", "id": "1"}},
        }).status_code == 403
        assert client.put("/perc-allowed/_doc/bad?refresh=true", auth=admin, json={
            "query": {"terms": {"tag": {"index": "lookup-private", "id": "1", "path": "tags"}}},
        }).status_code == 201
        assert client.post("/perc-allowed/_search", auth=analyst, json={
            "query": {"percolate": {"field": "query", "document": {"tag": "red"}}},
        }).status_code == 403

        # By-query writes: require both search_indices and write_documents
        assert client.post("/logs-allowed/_update_by_query", auth=analyst, json={"query": {"match_all": {}}}).status_code == 403
        assert client.post("/logs-allowed/_update_by_query", auth=writer_only, json={"query": {"match_all": {}}}).status_code == 403
        assert client.post("/logs-private/_update_by_query", auth=editor, json={"query": {"match_all": {}}}).status_code == 403
        assert client.post("/logs-allowed/_delete_by_query", auth=editor, json={
            "query": {"terms": {"tag": {"index": "lookup-private", "id": "1", "path": "tags"}}},
        }).status_code == 403
        r = client.post("/logs-allowed/_update_by_query?refresh=true", auth=editor, json={
            "query": {"term": {"tag": "red"}}, "script": {"source": "ctx._source.tag = 'blue'"},
        })
        assert r.status_code == 200 and r.json()["updated"] == 2, r.text
        r = client.post("/logs-allowed/_delete_by_query?refresh=true", auth=editor, json={"query": {"term": {"tag": "blue"}}})
        assert r.status_code == 200 and r.json()["deleted"] == 2, r.text


def test_search_grants_check_concrete_indices_and_lookup_documents(tmp_path, certificates):
    auth_file = tmp_path / "users.json"
    auth_file.write_text(json.dumps({
        "roles": {"analyst": {"search_indices": ["logs-allowed"], "read_documents": ["lookup-visible"]}},
        "users": {"admin": auth_user("admin password", ["all_access"]),
                  "analyst": auth_user("analyst password", ["analyst"])},
    }))
    ctx = ssl.create_default_context(cafile=str(certificates / "ca.pem"))
    admin = ("admin", "admin password")
    analyst = ("analyst", "analyst password")
    with server(tmp_path / "data", SLOP_AUTH_FILE=str(auth_file),
                SLOP_TLS_CERT_FILE=str(certificates / "server.pem"),
                SLOP_TLS_KEY_FILE=str(certificates / "server.key")) as port, httpx.Client(
        base_url=f"https://127.0.0.1:{port}", verify=ctx, trust_env=False
    ) as client:
        for name in ("logs-allowed", "logs-private"):
            r = client.put(f"/{name}", auth=admin, json={"mappings": {"properties": {"tag": {"type": "keyword"}}}})
            assert r.status_code == 200, r.text
            r = client.put(f"/{name}/_doc/1?refresh=true", auth=admin, json={"tag": "red"})
            assert r.status_code == 201, r.text
        r = client.post("/_aliases", auth=admin, json={"actions": [
            {"add": {"index": "logs-allowed", "alias": "logs-view"}},
            {"add": {"index": "logs-allowed", "alias": "logs-mixed"}},
            {"add": {"index": "logs-private", "alias": "logs-mixed"}},
        ]})
        assert r.status_code == 200, r.text
        for name in ("lookup-visible", "lookup-private"):
            r = client.put(f"/{name}/_doc/1?refresh=true", auth=admin, json={"tags": ["red"]})
            assert r.status_code == 201, r.text

        def lookup(index):
            return {"terms": {"tag": {"index": index, "id": "1", "path": "tags"}}}

        def denied(response, action="indices:data/read/search"):
            assert response.status_code == 403, response.text
            error = response.json()["error"]
            assert error["type"] == "security_exception" and f"[{action}]" in error["reason"]

        for target in ("logs-allowed", "logs-view"):
            r = client.post(f"/{target}/_search", auth=analyst, json={})
            assert r.status_code == 200, r.text
            assert [hit["_index"] for hit in r.json()["hits"]["hits"]] == ["logs-allowed"]

        for target in ("logs-private", "logs-mixed", "logs-*", "logs-allowed,logs-private"):
            denied(client.post(f"/{target}/_search", auth=analyst, json={}))
        assert client.post("/logs-private/_search", auth=admin, json={"size": 0}).status_code == 200
        denied(client.post("/logs-private/_search", auth=analyst, json={"size": 0}))

        r = client.post("/_msearch", auth=analyst, content=(
            '{"index":"logs-allowed"}\n{}\n{"index":"logs-private"}\n{}\n'
        ), headers={"Content-Type": "application/x-ndjson"})
        assert r.status_code == 200, r.text
        first, second = r.json()["responses"]
        assert first["status"] == 200 and first["hits"]["hits"][0]["_index"] == "logs-allowed"
        assert second["status"] == 403 and second["error"]["type"] == "security_exception"

        r = client.post("/logs-allowed/_search", auth=analyst, json={"query": lookup("lookup-visible")})
        assert r.status_code == 200 and len(r.json()["hits"]["hits"]) == 1, r.text
        denied(client.post("/logs-allowed/_search", auth=analyst, json={"query": lookup("lookup-private")}),
               "indices:data/read/get")
        r = client.put("/_search/pipeline/private-lookup", auth=admin, json={"request_processors": [
            {"filter_query": {"query": lookup("lookup-private")}},
        ]})
        assert r.status_code == 200, r.text
        denied(client.post("/logs-allowed/_search?search_pipeline=private-lookup", auth=analyst, json={}),
               "indices:data/read/get")
        assert client.put("/logs-allowed/_doc/2", auth=analyst, json={"tag": "red"}).status_code == 403


def test_write_and_bulk_grants_check_aliases_items_and_pipeline_targets(tmp_path, certificates):
    auth_file = tmp_path / "users.json"
    auth_file.write_text(json.dumps({
        "roles": {"writer": {"write_documents": ["docs-allowed*"], "bulk_indices": ["docs-*"]}},
        "users": {"admin": auth_user("admin password", ["all_access"]),
                  "writer": auth_user("writer password", ["writer"])},
    }))
    ctx = ssl.create_default_context(cafile=str(certificates / "ca.pem"))
    admin = ("admin", "admin password")
    writer = ("writer", "writer password")
    headers = {"Content-Type": "application/x-ndjson"}
    with server(tmp_path / "data", SLOP_AUTH_FILE=str(auth_file),
                SLOP_TLS_CERT_FILE=str(certificates / "server.pem"),
                SLOP_TLS_KEY_FILE=str(certificates / "server.key")) as port, httpx.Client(
        base_url=f"https://127.0.0.1:{port}", verify=ctx, trust_env=False
    ) as client:
        for name, alias in [("docs-allowed", "write-view"), ("docs-private", "docs-allowed-alias")]:
            r = client.put(f"/{name}", auth=admin, json={"aliases": {alias: {}}})
            assert r.status_code == 200, r.text
        r = client.put("/write-view/_doc/1", auth=writer, json={"value": 1})
        assert r.status_code == 201 and r.json()["_index"] == "docs-allowed", r.text
        r = client.post("/docs-allowed/_update/1", auth=writer, json={"doc": {"value": 2}})
        assert r.status_code == 200 and r.json()["result"] == "updated", r.text
        assert client.get("/docs-allowed/_doc/1", auth=admin).json()["_source"] == {"value": 2}
        assert client.delete("/docs-allowed/_doc/1", auth=writer).status_code == 200

        for name, action in [("docs-private", "indices:data/write/index"),
                             ("docs-allowed-alias", "indices:data/write/index"),
                             ("docs-allowed-new", "indices:admin/create")]:
            r = client.put(f"/{name}/_doc/1", auth=writer, json={"value": 1})
            assert r.status_code == 403, r.text
            error = r.json()["error"]
            assert error["type"] == "security_exception" and f"[{action}]" in error["reason"]
        assert client.head("/docs-allowed-new", auth=admin).status_code == 404

        r = client.post("/_bulk", auth=writer, headers=headers, content=(
            '{"index":{"_index":"docs-allowed","_id":"bulk"}}\n{"value":1}\n'
            '{"index":{"_index":"docs-private","_id":"bulk"}}\n{"value":2}\n'
        ))
        assert r.status_code == 200 and r.json()["errors"], r.text
        allowed, denied = (item["index"] for item in r.json()["items"])
        assert allowed["status"] == 201 and denied["status"] == 403
        assert denied["error"]["type"] == "security_exception"
        assert client.get("/docs-private/_doc/bulk", auth=admin).status_code == 404

        r = client.put("/_ingest/pipeline/private-target", auth=admin, json={"processors": [
            {"set": {"field": "_index", "value": "docs-private"}},
        ]})
        assert r.status_code == 200, r.text
        r = client.put("/docs-allowed/_doc/redirect?pipeline=private-target", auth=writer, json={"value": 1})
        assert r.status_code == 403, r.text
        r = client.post("/docs-allowed/_bulk?pipeline=private-target", auth=writer, headers=headers,
                        content='{"index":{"_id":"redirect"}}\n{"value":1}\n')
        assert r.status_code == 200 and r.json()["items"][0]["index"]["status"] == 403, r.text
        for name in ("docs-allowed", "docs-private"):
            assert client.get(f"/{name}/_doc/redirect", auth=admin).status_code == 404


def test_parent_memory_breaker(tmp_path):
    with server(tmp_path / "data", SLOP_MEMORY_LIMIT="64m") as port:
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
        try:
            conn.putrequest("POST", "/_bulk")
            conn.putheader("Content-Type", "application/x-ndjson")
            conn.putheader("Content-Length", str(65 << 20))
            conn.putheader("Expect", "100-continue")
            conn.endheaders()
            response = conn.getresponse()
            body = response.read()
            assert response.status == 429, body
            error = json.loads(body)["error"]
            assert error["type"] == "circuit_breaking_exception"
            assert error["bytes_wanted"] > error["bytes_limit"] > 0
        finally:
            conn.close()
        with httpx.Client(base_url=f"http://127.0.0.1:{port}", trust_env=False) as client:
            assert client.get("/_cluster/health").status_code == 200
            nodes = client.get("/_nodes/stats/breaker").json()["nodes"]
            assert next(iter(nodes.values()))["breakers"]["parent"]["tripped"] >= 1
            assert client.put("/test/_doc/1", json={"n": 1}).status_code == 201


def test_restore_cold_copy_to_an_empty_server(tmp_path):
    original = tmp_path / "original"
    with server(original) as port, httpx.Client(base_url=f"http://127.0.0.1:{port}", trust_env=False) as client:
        r = client.put("/restore-test", json={"aliases": {"restored-alias": {}}})
        assert r.status_code == 200, r.text
        r = client.put("/restore-test/_doc/1", json={"value": "stored"})
        assert r.status_code == 201, r.text
        original_doc = client.get("/restore-test/_doc/1").json()
        original_mapping = client.get("/restore-test/_mapping").json()

    restored = tmp_path / "restored"
    shutil.copytree(original, restored)
    with server(restored) as port, httpx.Client(base_url=f"http://127.0.0.1:{port}", trust_env=False) as client:
        assert client.get("/restore-test/_mapping").json() == original_mapping
        assert client.get("/restored-alias/_doc/1").json() == original_doc
        r = client.put("/restore-test/_doc/2", json={"value": "after restore"})
        assert r.status_code == 201 and r.json()["_seq_no"] > original_doc["_seq_no"], r.text


@pytest.mark.skipif(sys.platform != "linux", reason="requires Linux per-process file size limits")
def test_journal_failure_rejects_writes_until_restart(tmp_path):
    import resource

    data = tmp_path / "data"
    source = {"value": "a" * 8192}
    # Keep Python's ignored SIGXFSZ so the failed write returns EFBIG to the server.
    with server(data, exit_code=1, restore_signals=False) as port, httpx.Client(
        base_url=f"http://127.0.0.1:{port}", trust_env=False
    ) as client:
        r = client.put("/logs/_doc/_search", json=source, params={"refresh": "true"})
        assert r.status_code == 201, r.text
        r = client.get("/_nodes/_local/process")
        assert r.status_code == 200, r.text
        (node,) = r.json()["nodes"].values()
        pid = node["process"]["id"]
        # The acknowledged frame extends past this limit. Further appends fail.
        _, hard_limit = resource.prlimit(pid, resource.RLIMIT_FSIZE)
        old_limit = resource.prlimit(pid, resource.RLIMIT_FSIZE, (4096, hard_limit))
        r = client.put("/logs/_doc/failed", json={"value": "not acknowledged"})
        assert r.status_code == 503, r.text
        assert r.json()["error"]["type"] == "io_exception"

        resource.prlimit(pid, resource.RLIMIT_FSIZE, old_limit)
        r = client.put("/logs/_doc/_count", json={"value": "blocked"})
        assert r.status_code == 503, r.text
        assert client.get("/logs/_doc/_count").status_code == 404
        r = client.post("/logs/_search", json={"query": {"match_all": {}}})
        assert r.status_code == 200, r.text

    with server(data) as port, httpx.Client(base_url=f"http://127.0.0.1:{port}", trust_env=False) as client:
        r = client.get("/logs/_doc/_search")
        assert r.status_code == 200 and r.json()["_source"] == source, r.text
        assert client.get("/logs/_doc/failed").status_code == 404
        r = client.put("/logs/_doc/_count", json={"value": "after restart"})
        assert r.status_code == 201, r.text
