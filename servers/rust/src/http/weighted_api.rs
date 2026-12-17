//! Weighted shard routing API:
//! - GET/PUT/DELETE /_cluster/routing/awareness/{attr}/weights
//! - DELETE /_cluster/routing/awareness/weights

use std::collections::{HashMap, HashSet};

use axum::response::Response;
use serde_json::{json, Map, Value};

use crate::errors::{err_response, json_response, ApiError};
use crate::http::{method_not_allowed, Req};
use crate::model::Store;

pub(crate) fn format_weight_float(f: f64) -> String {
    if f == 0.0 {
        return "0.0".to_string();
    }
    let s = format!("{}", f);
    if s.contains('.') {
        s
    } else {
        format!("{}.0", s)
    }
}

pub(crate) fn cluster_awareness_attrs(store: &Store) -> Vec<String> {
    let raw = crate::http::cluster::cluster_setting_str(
        store,
        "cluster.routing.allocation.awareness.attributes",
    );
    raw.split(',')
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .collect()
}

pub(crate) fn is_awareness_attr(store: &Store, attr: &str) -> bool {
    cluster_awareness_attrs(store).iter().any(|a| a == attr)
}

pub(crate) fn is_weighted_routing_ignored(store: &Store) -> bool {
    crate::http::cluster::cluster_setting_str(store, "cluster.routing.ignore_weighted_routing")
        .trim()
        .eq_ignore_ascii_case("true")
}

pub(crate) fn is_weighted_routing_strict(store: &Store) -> bool {
    let v = crate::http::cluster::cluster_setting_str(store, "cluster.routing.weighted.strict");
    let v = v.trim();
    if v.is_empty() {
        return true;
    }
    !v.eq_ignore_ascii_case("false")
}

pub(crate) fn active_zero_weight_zones(store: &Store) -> Option<(String, HashSet<String>)> {
    if is_weighted_routing_ignored(store)
        || store.weighted_attr.is_empty()
        || store.weighted_weights.is_empty()
    {
        return None;
    }
    let zeros: HashSet<String> = store
        .weighted_weights
        .iter()
        .filter(|(_, &w)| w == 0.0)
        .map(|(k, _)| k.clone())
        .collect();
    if zeros.is_empty() {
        return None;
    }
    Some((store.weighted_attr.clone(), zeros))
}

pub(crate) fn is_local_node_weighed_away(store: &Store) -> bool {
    let Some((attr, zeros)) = active_zero_weight_zones(store) else {
        return false;
    };
    let snap = crate::cluster::snapshot();
    snap.local
        .attrs
        .get(&attr)
        .map(|z| zeros.contains(z))
        .unwrap_or(false)
}

fn invalid_awareness_attr_err(req: &Req, attr: &str, is_mutating: bool) -> ApiError {
    let err_type = if is_mutating
        && req
            .headers
            .get("x-slop-forwarded")
            .and_then(|v| v.to_str().ok())
            == Some("1")
    {
        "illegal_argument_exception"
    } else {
        "action_request_validation_exception"
    };
    ApiError::new(
        err_type,
        &format!(
            "Validation Failed: 1: invalid awareness attribute {} requested for weighted routing;",
            attr
        ),
        400,
    )
}

pub(crate) fn handle_weighted_routing(store: &mut Store, req: &Req, segs: &[String]) -> Response {
    if segs.len() == 2 && segs[0] == "awareness" && segs[1] == "weights" {
        if req.method != "DELETE" {
            let mut resp = json_response(
                405,
                json!({
                    "error": format!(
                        "Incorrect HTTP method for uri [/_cluster/routing/awareness/weights] and method [{}], allowed: [DELETE]",
                        req.method
                    ),
                    "status": 405,
                }),
            );
            resp.headers_mut()
                .insert("allow", "DELETE".parse().unwrap());
            return resp;
        }
        return handle_weighted_routing_delete(store, req, "");
    }
    if segs.len() == 3 && segs[0] == "awareness" && segs[2] == "weights" {
        let attr = segs[1].as_str();
        return match req.method.as_str() {
            "GET" => handle_weighted_routing_get(store, req, attr),
            "PUT" => handle_weighted_routing_put(store, req, attr),
            "DELETE" => handle_weighted_routing_delete(store, req, attr),
            _ => method_not_allowed(req, &["GET", "PUT", "DELETE"]),
        };
    }
    crate::errors::no_handler(&req.method, &req.path)
}

fn handle_weighted_routing_get(store: &Store, req: &Req, attr: &str) -> Response {
    if !is_awareness_attr(store, attr) {
        return err_response(invalid_awareness_attr_err(req, attr, false));
    }
    let snap = crate::cluster::snapshot();
    let mut weights_out = Map::new();
    if store.weighted_attr == attr {
        for (k, &v) in &store.weighted_weights {
            weights_out.insert(k.clone(), json!(format_weight_float(v)));
        }
    }
    let mut resp = Map::new();
    resp.insert("weights".into(), Value::Object(weights_out));
    resp.insert(
        "discovered_cluster_manager".into(),
        json!(!snap.manager_id.is_empty()),
    );
    if store.weighted_init {
        resp.insert("_version".into(), json!(store.weighted_version));
    }
    json_response(200, Value::Object(resp))
}

fn handle_weighted_routing_put(store: &mut Store, req: &Req, attr: &str) -> Response {
    let body: Map<String, Value> = if req.body.is_empty() {
        Map::new()
    } else {
        match serde_json::from_slice::<Value>(&req.body) {
            Ok(Value::Object(m)) => m,
            Ok(_) => {
                return err_response(ApiError::new(
                    "parse_exception",
                    "Expected [START_OBJECT]",
                    400,
                ))
            }
            Err(e) => return err_response(ApiError::new("json_parse_exception", &e.to_string(), 400)),
        }
    };
    if !is_awareness_attr(store, attr) {
        return err_response(invalid_awareness_attr_err(req, attr, true));
    }

    let mut has_ver = false;
    let mut req_ver: i64 = 0;
    if let Some(raw_ver) = body.get("_version") {
        if !raw_ver.is_null() {
            has_ver = true;
            if let Some(n) = raw_ver.as_i64() {
                req_ver = n;
            } else {
                return err_response(ApiError::new(
                    "parse_exception",
                    &format!("failed to parse weighted routing request [{}], unknown type", attr),
                    400,
                ));
            }
        }
    }

    let Some(weights_map) = body.get("weights").and_then(|v| v.as_object()) else {
        return err_response(ApiError::new(
            "action_request_validation_exception",
            "Validation Failed: 1: Weights are missing;",
            400,
        ));
    };
    if weights_map.is_empty() {
        return err_response(ApiError::new(
            "action_request_validation_exception",
            "Validation Failed: 1: Weights are missing;",
            400,
        ));
    }

    let mut parsed: HashMap<String, f64> = HashMap::new();
    let mut zero_keys: Vec<String> = Vec::new();
    for (k, raw_val) in weights_map {
        let Some(str_val) = raw_val.as_str() else {
            return err_response(ApiError::new(
                "parse_exception",
                "failed to parse weighted routing request attribute [null], unknown type",
                400,
            ));
        };
        let f: f64 = match str_val.trim().parse::<f64>() {
            Ok(v) if v.is_finite() => v,
            _ => {
                return err_response(ApiError::new(
                    "number_format_exception",
                    &format!("For input string: \"{}\"", str_val),
                    400,
                ));
            }
        };
        parsed.insert(k.clone(), f);
        if f == 0.0 {
            zero_keys.push(k.clone());
        }
    }

    if !has_ver {
        return err_response(ApiError::new(
            "action_request_validation_exception",
            "Validation Failed: 1: Version is missing;",
            400,
        ));
    }

    if zero_keys.len() > 1 {
        zero_keys.sort();
        return err_response(ApiError::new(
            "action_request_validation_exception",
            &format!(
                "Validation Failed: 1: There are too many attribute values [{}] given zero weight [{}]. Maximum expected number of routing weights having zero weight is [1];",
                zero_keys.join(", "),
                zero_keys.len()
            ),
            400,
        ));
    }

    let expected_ver = if store.weighted_init {
        store.weighted_version
    } else {
        -1
    };
    if req_ver != expected_ver {
        return err_response(ApiError::new(
            "unsupported_weighted_routing_state_exception",
            &format!(
                "requested version is {} but cluster weighted routing metadata is at a different version {} ",
                req_ver, expected_ver
            ),
            409,
        ));
    }

    let snap = crate::cluster::snapshot();
    let mut required_zones: HashSet<String> = HashSet::new();
    for n in snap.data_nodes() {
        if let Some(z) = n.attrs.get(attr) {
            if !z.is_empty() {
                required_zones.insert(z.clone());
            }
        }
    }
    let (_, forced, _) = crate::http::allocation_api::cluster_awareness_config(store);
    for z in forced {
        if !z.is_empty() {
            required_zones.insert(z);
        }
    }
    let mut req_list: Vec<String> = required_zones.into_iter().collect();
    req_list.sort();
    for z in req_list {
        if !parsed.contains_key(&z) {
            return err_response(ApiError::new(
                "unsupported_weighted_routing_state_exception",
                &format!(
                    "weight for [{}] is not set and it is part of forced awareness value or a routing node has this attribute.",
                    z
                ),
                409,
            ));
        }
    }

    if store.decom_attr == attr && !store.decom_value.is_empty() {
        let wv = parsed.get(&store.decom_value).copied().unwrap_or(1.0);
        if !parsed.contains_key(&store.decom_value) || wv != 0.0 {
            return err_response(ApiError::new(
                "unsupported_weighted_routing_state_exception",
                &format!(
                    "weight for [{}] must be set to [0.0] as it is under decommission action",
                    store.decom_value
                ),
                409,
            ));
        }
    }

    store.weighted_init = true;
    store.weighted_version = expected_ver + 1;
    store.weighted_attr = attr.to_string();
    store.weighted_weights = parsed;
    store.bump_state();
    json_response(200, json!({"acknowledged": true}))
}

fn handle_weighted_routing_delete(store: &mut Store, req: &Req, attr: &str) -> Response {
    let body: Map<String, Value> = if req.body.is_empty() {
        Map::new()
    } else {
        match serde_json::from_slice::<Value>(&req.body) {
            Ok(Value::Object(m)) => m,
            _ => Map::new(),
        }
    };
    if !attr.is_empty() && !is_awareness_attr(store, attr) {
        return err_response(invalid_awareness_attr_err(req, attr, true));
    }
    if store.weighted_weights.is_empty() || (!attr.is_empty() && store.weighted_attr != attr) {
        let eff_attr = if attr.is_empty() {
            store.weighted_attr.as_str()
        } else {
            attr
        };
        return err_response(ApiError::new(
            "resource_not_found_exception",
            &format!(
                "weighted routing metadata does not have weights set for awareness attribute {}",
                eff_attr
            ),
            404,
        ));
    }
    let req_ver = body
        .get("_version")
        .and_then(|v| v.as_i64())
        .unwrap_or(-2);
    if req_ver != store.weighted_version {
        return err_response(ApiError::new(
            "unsupported_weighted_routing_state_exception",
            &format!(
                "requested version is {} but cluster weighted routing metadata is at a different version {} ",
                req_ver, store.weighted_version
            ),
            409,
        ));
    }
    store.weighted_weights.clear();
    store.weighted_version += 1;
    store.bump_state();
    json_response(200, json!({"acknowledged": true}))
}
