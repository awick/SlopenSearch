"""Compatibility cases found while running a real application's OpenSearch
integration suite against SlopenSearch:

- `range` queries on `date` fields with integer `epoch_millis` bounds and
  `"format": "epoch_millis"` (both positive timestamps and negative/pre-epoch
  timestamps, at top level and inside a `filter` aggregation);
- `cardinality` and `missing` sub-aggregations on a nested object's `keyword`
  field (both explicitly mapped `keyword` and dynamically mapped `text` with
  a `.keyword` subfield) when some or all documents omit the field;
- `terms` aggregation with `"missing": ""` (empty string) must still emit a
  bucket with key `""` for documents missing the field;
- `percentiles` with a Painless script inside a `filter` aggregation
  (`bool.should` of `exists` clauses with `minimum_should_match: 1`) must not
  evaluate the script on filtered-out documents or fail when one of the
  checked fields is absent/unmapped, and must match OpenSearch's TDigest
  50th percentile for two values `[1000, 2000]` (`2000.0`);
- Point-in-Time (`_search/point_in_time`) pagination with `search_after`,
  `query: {"bool": {"must": []}}`, and sorting by a `date` field + `_id`
  (both on concrete indices and through aliases, plus `_count` with an empty
  `bool.must`).
"""
import json
import uuid

import pytest

pytestmark = [pytest.mark.parity, pytest.mark.aggs]


def _bulk(client, index_or_alias, docs):
    lines = []
    for doc_id, doc in docs:
        lines.append(json.dumps({"index": {"_index": index_or_alias, "_id": str(doc_id)}}))
        lines.append(json.dumps(doc))
    r = client.post(
        "/_bulk",
        content=("\n".join(lines) + "\n").encode(),
        headers={"Content-Type": "application/x-ndjson"},
        params={"refresh": "true"},
    )
    assert r.status_code == 200 and not r.json()["errors"], r.text


# ---------------------------------------------------------------------------
# 1. Date range query with integer epoch_millis + format: "epoch_millis"
# ---------------------------------------------------------------------------


@pytest.mark.queries
def test_date_range_integer_epoch_millis_with_format(client, index_factory):
    name = index_factory(
        mappings={
            "properties": {
                "kind": {"type": "keyword"},
                "timestamp": {"type": "date"},
            }
        }
    )
    _bulk(
        client,
        name,
        [
            ("1", {"kind": "view", "timestamp": "2026-03-01T10:00:00Z"}),
            ("2", {"kind": "view", "timestamp": "2026-03-02T10:00:00Z"}),
            ("3", {"kind": "view", "timestamp": "2026-03-05T10:00:00Z"}),
        ],
    )
    # 2026-03-01T00:00:00Z .. 2026-03-03T00:00:00Z in epoch_millis (integers)
    gte_ms = 1772323200000
    lte_ms = 1772496000000

    # Top-level range query
    r = client.post(
        f"/{name}/_search",
        json={
            "size": 0,
            "query": {
                "range": {
                    "timestamp": {
                        "gte": gte_ms,
                        "lte": lte_ms,
                        "format": "epoch_millis",
                    }
                }
            },
        },
    )
    assert r.status_code == 200, r.text
    assert r.json()["hits"]["total"]["value"] == 2

    # Inside a filter aggregation's bool.must
    r = client.post(
        f"/{name}/_search",
        json={
            "size": 0,
            "aggs": {
                "views": {
                    "filter": {
                        "bool": {
                            "must": [
                                {"term": {"kind": "view"}},
                                {
                                    "range": {
                                        "timestamp": {
                                            "gte": gte_ms,
                                            "lte": lte_ms,
                                            "format": "epoch_millis",
                                        }
                                    }
                                },
                            ]
                        }
                    }
                }
            },
        },
    )
    assert r.status_code == 200, r.text
    assert r.json()["aggregations"]["views"]["doc_count"] == 2


@pytest.mark.queries
def test_date_range_negative_epoch_millis_with_format(client, index_factory):
    """Pre-epoch negative integer bounds (e.g. Go zero time.Time{}.UnixMilli())
    with format: 'epoch_millis' must be accepted."""
    name = index_factory(
        mappings={
            "properties": {
                "timestamp": {"type": "date"},
            }
        }
    )
    _bulk(
        client,
        name,
        [
            ("1", {"timestamp": "2026-03-01T10:00:00Z"}),
            ("2", {"timestamp": "2026-03-02T10:00:00Z"}),
        ],
    )
    r = client.post(
        f"/{name}/_search",
        json={
            "size": 0,
            "query": {
                "range": {
                    "timestamp": {
                        "gte": -62135596800000,
                        "lte": 1772496000000,
                        "format": "epoch_millis",
                    }
                }
            },
        },
    )
    assert r.status_code == 200, r.text
    assert r.json()["hits"]["total"]["value"] == 2


# ---------------------------------------------------------------------------
# 2. cardinality + missing sub-aggs on nested object keyword / .keyword
# ---------------------------------------------------------------------------


@pytest.mark.parametrize("dynamic_field", [False, True])
def test_cardinality_and_missing_for_omitted_nested_keyword(client, index_factory, dynamic_field):
    data_props = {} if dynamic_field else {"actorId": {"type": "keyword"}}
    name = index_factory(
        mappings={
            "properties": {
                "kind": {"type": "keyword"},
                "data": {"type": "object", "properties": data_props},
            }
        }
    )
    # 3 docs without data.actorId + 4 docs across 2 distinct actorIds
    _bulk(
        client,
        name,
        [
            ("1", {"kind": "start", "data": {}}),
            ("2", {"kind": "start", "data": {}}),
            ("3", {"kind": "start", "data": {}}),
            ("4", {"kind": "start", "data": {"actorId": "a-1"}}),
            ("5", {"kind": "start", "data": {"actorId": "a-1"}}),
            ("6", {"kind": "start", "data": {"actorId": "a-2"}}),
            ("7", {"kind": "start", "data": {"actorId": "a-2"}}),
        ],
    )
    field = "data.actorId.keyword" if dynamic_field else "data.actorId"
    r = client.post(
        f"/{name}/_search",
        json={
            "size": 0,
            "aggs": {
                "starts": {
                    "filter": {"term": {"kind": "start"}},
                    "aggs": {
                        "unique": {"cardinality": {"field": field, "precision_threshold": 40000}},
                        "without": {"missing": {"field": field}},
                    },
                }
            },
        },
    )
    assert r.status_code == 200, r.text
    starts = r.json()["aggregations"]["starts"]
    assert starts["doc_count"] == 7
    assert starts["unique"]["value"] == 2
    assert starts["without"]["doc_count"] == 3


@pytest.mark.parametrize("dynamic_field", [False, True])
def test_cardinality_and_missing_when_all_docs_omit_field(client, index_factory, dynamic_field):
    data_props = {} if dynamic_field else {"actorId": {"type": "keyword"}}
    name = index_factory(
        mappings={
            "properties": {
                "kind": {"type": "keyword"},
                "data": {"type": "object", "properties": data_props},
            }
        }
    )
    docs = [
        ("1", {"kind": "start", "data": {}}),
        ("2", {"kind": "start", "data": {}}),
        ("3", {"kind": "start", "data": {}}),
    ]
    if dynamic_field:
        # Ensure the dynamic field exists in the index mapping via another event type
        docs.append(("4", {"kind": "other", "data": {"actorId": "a-1"}}))
    _bulk(client, name, docs)

    field = "data.actorId.keyword" if dynamic_field else "data.actorId"
    r = client.post(
        f"/{name}/_search",
        json={
            "size": 0,
            "aggs": {
                "starts": {
                    "filter": {"term": {"kind": "start"}},
                    "aggs": {
                        "unique": {"cardinality": {"field": field, "precision_threshold": 40000}},
                        "without": {"missing": {"field": field}},
                    },
                }
            },
        },
    )
    assert r.status_code == 200, r.text
    starts = r.json()["aggregations"]["starts"]
    assert starts["doc_count"] == 3
    assert starts["unique"]["value"] == 0
    assert starts["without"]["doc_count"] == 3


# ---------------------------------------------------------------------------
# 3. terms aggregation with "missing": "" (empty string)
# ---------------------------------------------------------------------------


def test_terms_agg_missing_empty_string_creates_bucket(client, index_factory):
    name = index_factory(
        mappings={
            "properties": {
                "kind": {"type": "keyword"},
                "data": {
                    "type": "object",
                    "properties": {
                        "itemId": {"type": "keyword"},
                        "itemCode": {"type": "keyword"},
                    },
                },
            }
        }
    )
    _bulk(
        client,
        name,
        [
            ("1", {"kind": "start", "data": {"itemId": "41"}}),
            ("2", {"kind": "start", "data": {"itemId": "41"}}),
            ("3", {"kind": "start", "data": {"itemId": "57", "itemCode": "q_ok"}}),
        ],
    )
    r = client.post(
        f"/{name}/_search",
        json={
            "size": 0,
            "aggs": {
                "byId": {
                    "terms": {"field": "data.itemId", "size": 100},
                    "aggs": {
                        "byCode": {
                            "terms": {"field": "data.itemCode", "size": 100, "missing": ""}
                        }
                    },
                }
            },
        },
    )
    assert r.status_code == 200, r.text
    by_id = {b["key"]: b["byCode"]["buckets"] for b in r.json()["aggregations"]["byId"]["buckets"]}
    assert by_id["41"] == [{"key": "", "doc_count": 2}]
    assert by_id["57"] == [{"key": "q_ok", "doc_count": 1}]


# ---------------------------------------------------------------------------
# 4. percentiles with Painless script inside filter(bool.should(exists))
# ---------------------------------------------------------------------------


@pytest.mark.scripting
def test_percentiles_script_under_exists_filter_skips_untimed_docs(client, index_factory):
    """A document with neither timing field must be filtered out before the
    percentiles script runs, and a document with only the primary field must
    not fall through to the missing fallback field."""
    name = index_factory(
        mappings={
            "properties": {
                "kind": {"type": "keyword"},
                "data": {
                    "type": "object",
                    "properties": {
                        "itemId": {"type": "keyword"},
                        "durationMs": {"type": "long"},
                        "durationSec": {"type": "long"},
                    },
                },
            }
        }
    )
    _bulk(
        client,
        name,
        [
            # Has neither durationMs nor durationSec
            ("1", {"kind": "done", "data": {"itemId": "10"}}),
            # Has only durationMs
            ("2", {"kind": "done", "data": {"itemId": "11", "durationMs": 2000}}),
            # Has only durationSec
            ("3", {"kind": "done", "data": {"itemId": "12", "durationSec": 5}}),
        ],
    )
    script = (
        "if (doc.containsKey('data.durationMs') && doc['data.durationMs'].size() > 0) "
        "{ return doc['data.durationMs'].value; } "
        "return doc['data.durationSec'].value * 1000.0;"
    )
    r = client.post(
        f"/{name}/_search",
        json={
            "size": 0,
            "aggs": {
                "byId": {
                    "terms": {"field": "data.itemId", "size": 10},
                    "aggs": {
                        "timed": {
                            "filter": {
                                "bool": {
                                    "should": [
                                        {"exists": {"field": "data.durationMs"}},
                                        {"exists": {"field": "data.durationSec"}},
                                    ],
                                    "minimum_should_match": 1,
                                }
                            },
                            "aggs": {
                                "median": {
                                    "percentiles": {
                                        "percents": [50],
                                        "script": {"lang": "painless", "source": script},
                                    }
                                }
                            },
                        }
                    },
                }
            },
        },
    )
    assert r.status_code == 200, r.text
    buckets = {b["key"]: b["timed"] for b in r.json()["aggregations"]["byId"]["buckets"]}
    assert buckets["10"]["doc_count"] == 0
    assert buckets["11"]["doc_count"] == 1
    assert buckets["11"]["median"]["values"]["50.0"] == pytest.approx(2000.0, abs=1.0)
    assert buckets["12"]["doc_count"] == 1
    assert buckets["12"]["median"]["values"]["50.0"] == pytest.approx(5000.0, abs=1.0)


@pytest.mark.scripting
def test_percentiles_median_of_two_values_tdigest(client, index_factory):
    """50th percentile of two values [1000, 2000] via Painless script matches
    OpenSearch's AVLTreeDigest (returns 2000.0 for two unit-weight centroids)."""
    name = index_factory(
        mappings={
            "properties": {
                "data": {
                    "type": "object",
                    "properties": {
                        "durationSec": {"type": "long"},
                    },
                }
            }
        }
    )
    _bulk(
        client,
        name,
        [
            ("1", {"data": {"durationSec": 1}}),
            ("2", {"data": {"durationSec": 2}}),
        ],
    )
    script = (
        "if (doc.containsKey('data.durationMs') && doc['data.durationMs'].size() > 0) "
        "{ return doc['data.durationMs'].value; } "
        "return doc['data.durationSec'].value * 1000.0;"
    )
    r = client.post(
        f"/{name}/_search",
        json={
            "size": 0,
            "aggs": {
                "median": {
                    "percentiles": {
                        "percents": [50],
                        "script": {"lang": "painless", "source": script},
                    }
                }
            },
        },
    )
    assert r.status_code == 200, r.text
    assert r.json()["aggregations"]["median"]["values"]["50.0"] == pytest.approx(2000.0, abs=1.0)


# ---------------------------------------------------------------------------
# 5. Point-in-Time + search_after + empty bool.must + alias
# ---------------------------------------------------------------------------


@pytest.mark.search_api
@pytest.mark.parametrize("via_alias", [False, True])
def test_pit_search_after_with_empty_bool_must_and_date_id_sort(client, index_factory, via_alias):
    idx = index_factory(
        mappings={
            "properties": {
                "landedAt": {"type": "date"},
                "label": {"type": "keyword"},
            }
        }
    )
    target = idx
    if via_alias:
        target = f"alias-{uuid.uuid4().hex[:8]}"
        r = client.post(
            "/_aliases",
            json={"actions": [{"add": {"index": idx, "alias": target}}]},
        )
        assert r.status_code == 200, r.text

    _bulk(
        client,
        target,
        [
            ("r-1", {"landedAt": "2026-03-01T10:00:00Z", "label": "first"}),
            ("r-2", {"landedAt": "2026-03-01T11:00:00Z", "label": "second"}),
            ("r-3", {"landedAt": "2026-03-01T12:00:00Z", "label": "third"}),
        ],
    )

    empty_bool_query = {"bool": {"must": []}}

    # _count with empty bool.must
    rc = client.post(f"/{target}/_count", json={"query": empty_bool_query})
    assert rc.status_code == 200, rc.text
    assert rc.json()["count"] == 3

    # Create PIT (OpenSearch endpoint)
    rp = client.post(f"/{target}/_search/point_in_time", params={"keep_alive": "5m"})
    assert rp.status_code == 200, rp.text
    pit_id = rp.json()["pit_id"]

    collected = []
    search_after = None
    try:
        for _ in range(10):
            body = {
                "query": empty_bool_query,
                "pit": {"id": pit_id, "keep_alive": "5m"},
                "sort": [
                    {"landedAt": "asc"},
                    {"_id": {"order": "asc"}},
                ],
            }
            if search_after is not None:
                body["search_after"] = search_after
            rs = client.post("/_search", params={"size": "2"}, json=body)
            assert rs.status_code == 200, rs.text
            hits = rs.json()["hits"]["hits"]
            if not hits:
                break
            collected.extend(h["_id"] for h in hits)
            search_after = hits[-1]["sort"]
    finally:
        rd = client.request("DELETE", "/_search/point_in_time", json={"pit_id": [pit_id]})
        assert rd.status_code == 200, rd.text

    assert collected == ["r-1", "r-2", "r-3"]


@pytest.mark.search_api
def test_pit_snapshots_each_index_in_a_shared_alias(client, index_factory):
    mapping = {"properties": {"state": {"type": "keyword"}, "rank": {"type": "integer"}}}
    first = index_factory(mappings=mapping)
    second = index_factory(mappings=mapping)
    alias = f"alias-{uuid.uuid4().hex[:8]}"
    r = client.post("/_aliases", json={"actions": [
        {"add": {"index": name, "alias": alias}} for name in (first, second)
    ]})
    assert r.status_code == 200, r.text
    _bulk(client, first, [("same-id", {"state": "original", "rank": 1})])
    _bulk(client, second, [("same-id", {"state": "original", "rank": 2})])

    r = client.post(f"/{alias}/_search/point_in_time", params={"keep_alive": "1m"})
    assert r.status_code == 200, r.text
    pit_id = r.json()["pit_id"]
    try:
        assert r.json()["_shards"]["total"] == 2
        _bulk(client, first, [("same-id", {"state": "updated", "rank": 3})])
        _bulk(client, second, [("same-id", {"state": "updated", "rank": 4})])

        r = client.post("/_search", json={
            "pit": {"id": pit_id},
            "query": {"term": {"state": "original"}},
            "sort": [{"rank": "asc"}],
            "docvalue_fields": ["rank"],
        })
        assert r.status_code == 200, r.text
        hits = r.json()["hits"]["hits"]
        assert [(hit["_index"], hit["fields"]["rank"]) for hit in hits] == [
            (first, [1]), (second, [2]),
        ]
    finally:
        r = client.request("DELETE", "/_search/point_in_time", json={"pit_id": [pit_id]})
        assert r.status_code == 200, r.text
