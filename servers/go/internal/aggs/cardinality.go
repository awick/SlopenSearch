package aggs

import (
	"encoding/json"
	"fmt"
	"math"
	"net/netip"
	"strconv"
	"strings"

	"slopensearch/internal/apierr"
	"slopensearch/internal/dates"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/painless"
	"slopensearch/internal/search"
)

func canDirectCardinality(aggs map[string]any, hits []Hit, idx *model.Index, pathPrefix string) bool {
	if len(aggs) == 0 || pathPrefix != "" || idx == nil {
		return false
	}
	if derived, _ := idx.Mappings["derived"].(map[string]any); len(derived) != 0 {
		return false
	}
	for _, raw := range aggs {
		def, ok := raw.(map[string]any)
		if !ok || len(def) == 0 || aggTypeOf(def) != "cardinality" || len(subAggsOf(def)) > 0 {
			return false
		}
		if len(aggDefinitionTypes(def)) > 1 {
			return false
		}
		spec, ok := def["cardinality"].(map[string]any)
		if !ok {
			return false
		}
		if _, scripted := spec["script"]; scripted {
			return false
		}
		field, _ := jsonv.ToString(spec["field"])
		if field == "" || strings.Contains(field, ".") || strings.HasPrefix(field, "_") {
			return false
		}
	}
	for _, hit := range hits {
		if _, nested := hit.Doc["__slop_nested_ctx"]; nested {
			return false
		}
		if _, prepared := hit.Doc["__slop_id"]; prepared || hit.Idx != idx || hit.ID == "" {
			return false
		}
	}
	return true
}

func cardinalityAggDirect(spec map[string]any, hits []Hit, allDocs bool, idx *model.Index) (any, *apierr.Error) {
	allowed := map[string]bool{"field": true, "missing": true, "script": true, "precision_threshold": true, "format": true}
	if err := validateMetricParams("cardinality", spec, allowed); err != nil {
		return nil, err
	}
	if v, ok := jsonv.ToFloat(spec["precision_threshold"]); ok && v < 0 {
		return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
			Reason: "Failed to parse aggregation [a]",
			CausedBy: &apierr.Error{Type: "illegal_argument_exception",
				Reason: fmt.Sprintf("[precisionThreshold] must be greater than or equal to 0. Found [%s] in [a]", jsonv.FormatNumber(v))}}
	}
	precision, specified := jsonv.ToFloat(spec["precision_threshold"])
	sketch := newCardinalitySketch(precision, specified)
	field, _ := jsonv.ToString(spec["field"])
	def, _ := mapping.FieldDef(idx, field)
	fieldType, _ := def["type"].(string)
	missing, hasMissing := metricMissingValue(spec)

	var numCol *model.NumericSortColumn
	if (allDocs && len(idx.Order) > 0) || (!allDocs && len(hits) > 0 && hits[0].Ordinal > 0) {
		switch fieldType {
		case "date", "date_nanos", "byte", "short", "integer", "long":
			numCol = idx.SortNumericColumn(field, false)
		case "double", "float", "half_float", "scaled_float":
			numCol = idx.SortNumericColumn(field, true)
		}
	}

	if numCol != nil {
		if allDocs {
			order := idx.Order
			for pos := range order {
				if bits, present, ok := numCol.RawBits(pos); ok {
					if present {
						sketch.add(cardinalityNumericHash(bits))
					} else if hasMissing {
						addCardinalityValue(&sketch, fieldType, def, missing)
					}
					continue
				}
				id := order[pos]
				raw, _ := rootAggValue(idx.Docs[id], idx.DocValues[id], field)
				if raw == nil && hasMissing {
					raw = missing
				}
				if !addCardinalityValue(&sketch, fieldType, def, raw) && hasMissing && raw != nil {
					addCardinalityValue(&sketch, fieldType, def, missing)
				}
			}
			return map[string]any{"value": sketch.count()}, nil
		}
		for _, hit := range hits {
			if bits, present, ok := numCol.RawBits(hit.Ordinal - 1); ok {
				if present {
					sketch.add(cardinalityNumericHash(bits))
				} else if hasMissing {
					addCardinalityValue(&sketch, fieldType, def, missing)
				}
				continue
			}
			raw, _ := rootAggValue(hit.Doc, idx.DocValues[hit.ID], field)
			if raw == nil && hasMissing {
				raw = missing
			}
			if !addCardinalityValue(&sketch, fieldType, def, raw) && hasMissing && raw != nil {
				addCardinalityValue(&sketch, fieldType, def, missing)
			}
		}
		return map[string]any{"value": sketch.count()}, nil
	}

	if allDocs {
		for _, id := range idx.Order {
			raw, _ := rootAggValue(idx.Docs[id], idx.DocValues[id], field)
			if raw == nil && hasMissing {
				raw = missing
			}
			if !addCardinalityValue(&sketch, fieldType, def, raw) && hasMissing && raw != nil {
				addCardinalityValue(&sketch, fieldType, def, missing)
			}
		}
		return map[string]any{"value": sketch.count()}, nil
	}

	for _, hit := range hits {
		raw, _ := rootAggValue(hit.Doc, idx.DocValues[hit.ID], field)
		if raw == nil && hasMissing {
			raw = missing
		}
		if !addCardinalityValue(&sketch, fieldType, def, raw) && hasMissing && raw != nil {
			addCardinalityValue(&sketch, fieldType, def, missing)
		}
	}
	return map[string]any{"value": sketch.count()}, nil
}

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
