use super::hll::{numeric_hash, string_hash, CardinalitySketch};
use super::{date_ms_of, doc_field_values, field_reader, run_agg_script};
use crate::errors::ApiError;
use crate::jsonv::{to_f64, value_to_string};
use crate::model::Index;
use serde_json::{json, Map, Value};
use std::net::IpAddr;

pub(super) fn aggregate(
    idx: &Index,
    docs: &[&Value],
    field: &str,
    prefix: &str,
    spec: &Map<String, Value>,
    script: Option<&str>,
    params: &Map<String, Value>,
) -> Result<Value, ApiError> {
    let mut sketch = CardinalitySketch::new(spec.get("precision_threshold").and_then(to_f64));
    let missing = spec.get("missing");
    let reader = field_reader(idx, field, prefix);
    let field_type = reader.ftype.as_str();
    for doc in docs {
        if let Some(script) = script.filter(|_| field.is_empty()) {
            let result = run_agg_script(idx, doc, script, params, None)?;
            add_value(&mut sketch, "script", &result);
            continue;
        }
        let values = doc_field_values(idx, doc, field, prefix);
        if values.is_empty() {
            if let Some(missing) = missing {
                add_value(&mut sketch, field_type, missing);
            }
        }
        for value in &values {
            if let Some(script) = script {
                let result = run_agg_script(idx, doc, script, params, Some(value))?;
                add_value(&mut sketch, "script", &result);
            } else {
                add_value(&mut sketch, field_type, value);
            }
        }
    }
    Ok(json!({"value": sketch.count()}))
}

fn add_value(sketch: &mut CardinalitySketch, field_type: &str, value: &Value) {
    match value {
        Value::Null => return,
        Value::Array(items) => {
            for item in items {
                add_value(sketch, field_type, item);
            }
            return;
        }
        _ => {}
    }
    if let Some(hash) = field_hash(field_type, value) {
        sketch.add(hash);
    }
}

fn field_hash(field_type: &str, value: &Value) -> Option<u64> {
    let bits = match field_type {
        "boolean" => Some(u64::from(
            value
                .as_bool()
                .unwrap_or_else(|| value.as_str() == Some("true")),
        )),
        "date" | "date_nanos" => date_ms_of(value).map(|n| n as u64),
        "byte" | "short" | "integer" | "long" => value
            .as_i64()
            .or_else(|| value.as_str().and_then(|s| s.parse().ok()))
            .or_else(|| to_f64(value).map(|f| f as i64))
            .map(|n| n as u64),
        "float" | "double" | "half_float" | "scaled_float" | "unsigned_long" => {
            to_f64(value).map(f64::to_bits)
        }
        "script" => value.as_f64().map(f64::to_bits),
        "ip" => {
            if let Some(ip) = value.as_str().and_then(|v| v.parse::<IpAddr>().ok()) {
                let octets = match ip {
                    IpAddr::V4(v) => v.to_ipv6_mapped().octets(),
                    IpAddr::V6(v) => v.octets(),
                };
                return Some(super::hll::bytes_hash(&octets));
            }
            None
        }
        _ => None,
    };
    if let Some(bits) = bits {
        Some(numeric_hash(bits))
    } else if let Some(s) = value.as_str() {
        Some(string_hash(s))
    } else if value.is_object() {
        Some(string_hash(&value.to_string()))
    } else {
        value_to_string(value).map(|s| string_hash(&s))
    }
}
