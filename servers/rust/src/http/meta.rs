use crate::errors::{json_response, no_handler};
use crate::model::Store;
use crate::http::Req;
use axum::response::Response;
use serde_json::{json, Value};

/// Routes `_cluster`, `_nodes`, `_tasks`, `_remote`, `_template`,
/// `_index_template`, `_component_template`, `_data_stream`, `_resolve`,
/// `_reindex`. Returns None when not handled. Mirrors Go routeServerEndpoints.
pub fn route_server_endpoints(store: &mut Store, req: &Req, segs: &[String]) -> Option<Response> {
    match segs[0].as_str() {
        "_ingest" => {
            return Some(crate::http::ingest_api::handle_ingest(store, req, &segs[1..]));
        }
        "_scripts" => {
            return Some(crate::http::scripts::handle_scripts(store, req, &segs[1..]));
        }
        "_script_context" if segs.len() == 1 => {
            return Some(crate::errors::json_response(
                200,
                crate::http::script_meta::script_context_listing(),
            ));
        }
        "_script_language" if segs.len() == 1 => {
            return Some(crate::errors::json_response(
                200,
                crate::http::script_meta::script_language_listing(),
            ));
        }
        "_cluster" => {
            if segs.len() == 1 {
                return Some(no_handler(&req.method, &req.path));
            }
            let resp = match segs[1].as_str() {
                "health" => {
                    let spec = if segs.len() == 3 {
                        segs[2].as_str()
                    } else if segs.len() > 3 {
                        return Some(no_handler(&req.method, &req.path));
                    } else {
                        ""
                    };
                    Some(crate::http::cluster::handle_health(store, req, spec))
                }
                "state" => {
                    let (metrics, spec) = match segs.len() {
                        3 => (segs[2].as_str(), ""),
                        4 => (segs[2].as_str(), segs[3].as_str()),
                        _ if segs.len() > 4 => return Some(no_handler(&req.method, &req.path)),
                        _ => ("", ""),
                    };
                    Some(crate::http::cluster::handle_cluster_state(
                        store, req, metrics, spec,
                    ))
                }
                "stats" => {
                    let spec = if segs.len() == 3 {
                        segs[2].clone()
                    } else if segs.len() == 4 && segs[2] == "nodes" {
                        segs[3].clone()
                    } else if segs.len() > 3 {
                        return Some(no_handler(&req.method, &req.path));
                    } else {
                        String::new()
                    };
                    Some(crate::http::cluster::handle_cluster_stats(store, req, &spec))
                }
                "settings" => {
                    if segs.len() > 2 {
                        return Some(no_handler(&req.method, &req.path));
                    }
                    Some(crate::http::cluster::handle_cluster_settings(store, req))
                }
                "allocation" => {
                    if segs.len() == 3 && segs[2] == "explain" {
                        Some(crate::http::cluster::handle_allocation_explain(store, req))
                    } else {
                        Some(no_handler(&req.method, &req.path))
                    }
                }
                "pending_tasks" => Some(crate::http::cluster::handle_pending_tasks(store, req)),
                "voting_config_exclusions" => {
                    Some(crate::http::cluster::handle_voting_config_exclusions(store, req))
                }
                "reroute" => Some(crate::http::allocation_api::handle_reroute(store, req)),
                "routing" => Some(crate::http::weighted_api::handle_weighted_routing(
                    store,
                    req,
                    &segs[2..],
                )),
                "decommission" => Some(crate::http::decommission_api::handle_decommission(
                    store,
                    req,
                    &segs[2..],
                )),
                _ => Some(no_handler(&req.method, &req.path)),
            };
            return resp;
        }
        "_nodes" => return Some(crate::http::nodes::handle_nodes(store, req, &segs[1..])),
        "_tasks" => return Some(crate::http::nodes::handle_tasks(store, req, &segs[1..])),
        "_remote" => {
            return Some(if segs.len() == 2 && segs[1] == "info" {
                crate::http::cluster::handle_remote_info(store, req)
            } else {
                no_handler(&req.method, &req.path)
            });
        }
        "_template" => return Some(crate::http::templates::handle_legacy_template(store, req, &segs[1..])),
        "_index_template" => {
            return Some(
                if segs.len() >= 2 && (segs[1] == "_simulate" || segs[1] == "_simulate_index") {
                    crate::http::templates::handle_index_template_simulate(store, req, &segs[1..])
                } else {
                    crate::http::templates::handle_composable_template(store, req, &segs[1..])
                },
            );
        }
        "_component_template" => {
            return Some(crate::http::templates::handle_component_template(store, req, &segs[1..]));
        }
        "_data_stream" => {
            return Some(match segs.len() {
                1 => crate::http::datastreams::handle_data_stream(store, req, "*"),
                2 => crate::http::datastreams::handle_data_stream(store, req, &segs[1]),
                3 if segs[2] == "_stats" => {
                    crate::http::datastreams::handle_data_stream_stats(store, req, &segs[1])
                }
                _ => no_handler(&req.method, &req.path),
            });
        }
        "_resolve" => {
            return Some(if segs.len() == 3 && segs[1] == "index" {
                crate::http::resolve_index::handle_resolve_index(store, req, &segs[2])
            } else {
                no_handler(&req.method, &req.path)
            });
        }
        "_reindex" => return Some(crate::http::reindex::handle_reindex(store, req)),
        _ => None,
    }
}
