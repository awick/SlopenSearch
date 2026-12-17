//! Zone decommission & recommission API:
//! - GET    /_cluster/decommission/awareness/{attr}/_status
//! - PUT    /_cluster/decommission/awareness/{attr}/{value}
//! - DELETE /_cluster/decommission/awareness

use axum::response::Response;
use serde_json::{json, Value};

use crate::errors::{err_response, json_response, ApiError};
use crate::http::{method_not_allowed, Req};
use crate::model::Store;

fn parse_time_valid(v: &str) -> bool {
    let v = v.trim();
    if v.is_empty() {
        return false;
    }
    for suf in ["ms", "s", "m", "h", "d"] {
        if let Some(num) = v.strip_suffix(suf) {
            return num.parse::<f64>().map(|f| f.is_finite() && f >= 0.0).unwrap_or(false);
        }
    }
    false
}

pub(crate) fn handle_decommission(store: &mut Store, req: &Req, segs: &[String]) -> Response {
    if segs.len() == 1 && segs[0] == "awareness" {
        if req.method != "DELETE" {
            return method_not_allowed(req, &["DELETE"]);
        }
        store.decom_attr.clear();
        store.decom_value.clear();
        store.decom_status.clear();
        store.decom_req_id.clear();
        if let Some(cm) = crate::cluster::global() {
            cm.clear_decommissioned_zone();
        }
        store.bump_state();
        return json_response(200, json!({"acknowledged": true}));
    }
    if segs.len() == 3 && segs[0] == "awareness" && segs[2] == "_status" {
        if req.method != "GET" {
            return method_not_allowed(req, &["GET"]);
        }
        let attr = segs[1].as_str();
        if store.decom_attr == attr
            && !store.decom_value.is_empty()
            && !store.decom_status.is_empty()
        {
            return json_response(200, json!({ store.decom_value.clone(): store.decom_status.clone() }));
        }
        return json_response(200, json!({}));
    }
    if segs.len() == 3 && segs[0] == "awareness" {
        if req.method != "PUT" {
            return method_not_allowed(req, &["PUT"]);
        }
        let attr = segs[1].as_str();
        let val = segs[2].as_str();
        if val.is_empty() || req.path.ends_with('/') {
            return json_response(
                400,
                json!({"error": format!("no handler found for uri [{}] and method [{}]", req.path, req.method)}),
            );
        }
        return handle_decommission_put(store, req, attr, val);
    }
    json_response(
        400,
        json!({"error": format!("no handler found for uri [{}] and method [{}]", req.path, req.method)}),
    )
}

fn handle_decommission_put(store: &mut Store, req: &Req, attr: &str, val: &str) -> Response {
    let delay_str = req.param("delay_timeout").unwrap_or("");
    let no_delay = req.bool_param("no_delay");
    if !delay_str.is_empty() {
        if !parse_time_valid(delay_str) {
            return err_response(ApiError::new(
                "illegal_argument_exception",
                &format!(
                    "failed to parse setting [delay_timeout] with value [{}] as a time value: unit is missing or unrecognized",
                    delay_str
                ),
                400,
            ));
        }
        if no_delay {
            return err_response(ApiError::new(
                "action_request_validation_exception",
                &format!(
                    "Validation Failed: 1: Invalid decommission request. no_delay is true and delay_timeout is set to [{}];",
                    delay_str
                ),
                400,
            ));
        }
    }

    let prefix = format!(
        "[DecommissionAttribute{{attributeName='{}', attributeValue='{}'}}] ",
        attr, val
    );
    if !store.decom_attr.is_empty() && !store.decom_value.is_empty() {
        if store.decom_attr == attr && store.decom_value == val {
            return err_response(ApiError::new(
                "decommissioning_failed_exception",
                &format!(
                    "{}same request is already in status [{}]",
                    prefix, store.decom_status
                ),
                400,
            ));
        }
        return err_response(ApiError::new(
            "decommissioning_failed_exception",
            &format!(
                "{}one awareness attribute [DecommissionAttribute{{attributeName='{}', attributeValue='{}'}}] already successfully decommissioned, recommission before triggering another decommission",
                prefix, store.decom_attr, store.decom_value
            ),
            400,
        ));
    }

    if !crate::http::weighted_api::is_awareness_attr(store, attr) {
        return err_response(ApiError::new(
            "decommissioning_failed_exception",
            &format!("{}invalid awareness attribute requested for decommissioning", prefix),
            400,
        ));
    }

    let (_, forced, _) = crate::http::allocation_api::cluster_awareness_config(store);
    if forced.is_empty() {
        return err_response(ApiError::new(
            "decommissioning_failed_exception",
            &format!(
                "{}forced awareness attribute [{{}}] doesn't have the decommissioning attribute",
                prefix
            ),
            400,
        ));
    }

    if store.weighted_weights.is_empty() || store.weighted_attr != attr {
        return err_response(ApiError::new(
            "decommissioning_failed_exception",
            &format!("{}no weights are specified to attribute [{}]", prefix, attr),
            400,
        ));
    }

    if !forced.iter().any(|z| z == val) {
        return err_response(ApiError::new(
            "decommissioning_failed_exception",
            &format!(
                "{}forced awareness attribute [{}] doesn't have the decommissioning attribute",
                prefix,
                forced.join(",")
            ),
            400,
        ));
    }

    let wt = store.weighted_weights.get(val).copied().unwrap_or(1.0);
    if !store.weighted_weights.contains_key(val) || wt != 0.0 {
        return err_response(ApiError::new(
            "decommissioning_failed_exception",
            &format!(
                "{}weight for decommissioned attribute is expected to be [0.0] but found [{}]",
                prefix,
                crate::http::weighted_api::format_weight_float(wt)
            ),
            400,
        ));
    }

    store.decom_attr = attr.to_string();
    store.decom_value = val.to_string();
    store.decom_status = "SUCCESSFUL".to_string();
    store.decom_req_id = store.next_id();
    store.bump_state();

    if let Some(cm) = crate::cluster::global() {
        let left_ids = cm.set_decommissioned_zone(attr, val);
        for id in left_ids {
            crate::http::allocation_api::on_node_left(store, &id);
        }
    }

    let _ = Value::Null;
    json_response(200, json!({"acknowledged": true}))
}
