package aggs

import (
	"encoding/json"
	"math"
	"net/netip"
	"strconv"

	"slopensearch/internal/apierr"
	"slopensearch/internal/dates"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/painless"
	"slopensearch/internal/search"
)

func cardinalityAgg(spec map[string]any, docs []map[string]any, idx *model.Index, pathPrefix string) (any, *apierr.Error) {
	precision, specified := jsonv.ToFloat(spec["precision_threshold"])
	sketch := newCardinalitySketch(precision, specified)
	field, _ := jsonv.ToString(spec["field"])
	def, _ := mapping.FieldDef(idx, resolveField(field, pathPrefix))
	fieldType, _ := def["type"].(string)
	missing, hasMissing := metricMissingValue(spec)
	var script *search.CompiledScript
	if raw, ok := spec["script"]; ok {
		var err *apierr.Error
		script, err = prepareAggScript(idx, raw)
		if err != nil {
			return nil, err
		}
	}
	for _, doc := range docs {
		var raw any
		if field != "" {
			raw, _ = aggFieldValue(doc, field, pathPrefix)
			if raw == nil && hasMissing {
				raw = missing
			}
		}
		if script == nil {
			if !addCardinalityValue(&sketch, fieldType, def, raw) && hasMissing && raw != nil {
				addCardinalityValue(&sketch, fieldType, def, missing)
			}
			continue
		}
		var values []any
		flattenMetricRaw(raw, &values)
		results, err := aggScriptRun(script, idx, doc, values, field != "")
		if err != nil {
			return nil, err
		}
		for _, value := range results {
			if painless.IsNumber(value) {
				sketch.add(cardinalityNumericHash(math.Float64bits(painless.F64(value))))
			} else {
				addCardinalityValue(&sketch, "", nil, value)
			}
		}
	}
	return map[string]any{"value": sketch.count()}, nil
}

func addCardinalityValue(sketch *cardinalitySketch, fieldType string, def map[string]any, value any) bool {
	switch val := value.(type) {
	case nil:
		return false
	case []any:
		added := false
		for _, item := range val {
			added = addCardinalityValue(sketch, fieldType, def, item) || added
		}
		return added
	}
	if hash, ok := cardinalityFieldHash(fieldType, def, value); ok {
		sketch.add(hash)
		return true
	}
	return false
}

func cardinalityFieldHash(fieldType string, def map[string]any, value any) (uint64, bool) {
	switch fieldType {
	case "boolean":
		if value == true || value == "true" || value == int64(1) {
			return cardinalityNumericHash(1), true
		}
		return cardinalityNumericHash(0), true
	case "date", "date_nanos", "byte", "short", "integer", "long":
		if n, ok := jsonv.ToInt64(value); ok {
			return cardinalityNumericHash(uint64(n)), true
		}
		if str, ok := value.(string); ok {
			switch fieldType {
			case "date_nanos":
				if ns, _, ok := dates.ParseNanosAny(def, str); ok {
					return cardinalityNumericHash(uint64(ns)), true
				}
			case "date":
				if ms, ok := dates.ParseAny(def, str); ok {
					return cardinalityNumericHash(uint64(ms)), true
				}
			default:
				if n, err := strconv.ParseInt(str, 10, 64); err == nil {
					return cardinalityNumericHash(uint64(n)), true
				}
			}
		}
		if f, ok := jsonv.ToFloat(value); ok {
			return cardinalityNumericHash(uint64(int64(f))), true
		}
	case "double", "float", "half_float", "scaled_float", "unsigned_long":
		if f, ok := jsonv.ToFloat(value); ok {
			return cardinalityNumericHash(math.Float64bits(f)), true
		}
	case "ip":
		if str, ok := value.(string); ok {
			if addr, err := netip.ParseAddr(str); err == nil {
				ip := addr.As16()
				return cardinalityStringHash(string(ip[:])), true
			}
		}
	}
	if str, ok := jsonv.ToString(value); ok {
		return cardinalityStringHash(str), true
	}
	if gp, ok := value.(model.GeoPoint); ok {
		var buf [16]byte
		latBits := math.Float64bits(gp.Lat)
		lonBits := math.Float64bits(gp.Lon)
		for i := 0; i < 8; i++ {
			buf[i] = byte(latBits >> (8 * i))
			buf[8+i] = byte(lonBits >> (8 * i))
		}
		return cardinalityStringHash(string(buf[:])), true
	}
	if obj, ok := value.(map[string]any); ok {
		data, _ := json.Marshal(obj)
		return cardinalityStringHash(string(data)), true
	}
	return 0, false
}
