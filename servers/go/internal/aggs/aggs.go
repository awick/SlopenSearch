// Package aggs computes aggregations over the hits of a search: bucket,
// metric and pipeline aggregations, including scripted ones.
package aggs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"slopensearch/internal/apierr"
	"slopensearch/internal/dates"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/murmur3"
	"slopensearch/internal/ojson"
	"slopensearch/internal/painless"
	"slopensearch/internal/search"
)

func resolveField(field, pathPrefix string) string {
	if pathPrefix != "" && strings.HasPrefix(field, pathPrefix+".") {
		return strings.TrimPrefix(field, pathPrefix+".")
	}
	return field
}

func aggFieldValue(doc map[string]any, field, pathPrefix string) (any, bool) {
	return mapping.FieldValue(doc, resolveField(field, pathPrefix))
}

// injectAliasValues copies field-alias values into the aggregation document
// copy so aggregations can read them by the alias name.
func injectAliasValues(mappings map[string]any, prefix string, doc map[string]any) {
	props, ok := mappings["properties"].(map[string]any)
	if !ok {
		return
	}
	for name, raw := range props {
		def, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		if t, _ := def["type"].(string); t == "alias" {
			target, _ := def["path"].(string)
			if target == "" {
				continue
			}
			if _, present := mapping.FieldValue(doc, path); present {
				continue
			}
			if v, ok := mapping.FieldValue(doc, target); ok {
				doc[path] = jsonv.DeepCopy(v)
			}
			continue
		}
		injectAliasValues(def, path, doc)
	}
}

// Hit is a matched document as seen by aggregations.
type Hit struct {
	Idx     *model.Index
	ID      string
	Doc     map[string]any
	Score   float64
	Terms   []string
	Ordinal int // one-based position in the current search view
}

type aggField struct {
	mapped, text, fielddata bool
	analyzer                string
}

// injectAggDocValues replaces source values with indexed doc values so that
// aggregations see the same normalized values as OpenSearch. Text fields are
// only usable when fielddata is enabled, in which case analyzed terms are used.
func injectAggDocValues(h Hit, doc map[string]any, fields map[string]aggField) {
	dv := h.Idx.DocValues[h.ID]
	if dv.IsNil() {
		return
	}
	dv.ForEach(func(field string, vals []any) {
		info, known := fields[field]
		if !known {
			def, mapped := mapping.FieldDef(h.Idx, field)
			ft, _ := def["type"].(string)
			fd, _ := def["fielddata"].(bool)
			analyzer, _ := def["analyzer"].(string)
			info = aggField{mapped: mapped, text: search.TextLikeTypes[ft], fielddata: fd, analyzer: analyzer}
			fields[field] = info
		}
		if !info.mapped {
			return
		}
		if info.text {
			if !info.fielddata {
				return
			}
			toks := []any{}
			index := mapping.AnalysisIndex(h.Idx)
			for _, v := range vals {
				s, _ := jsonv.ScalarString(v)
				toks = appendFielddataTerms(toks, index, info.analyzer, s)
			}
			if len(toks) > 0 {
				doc[field] = toks
			} else {
				delete(doc, field)
			}
			return
		}
		if len(vals) == 0 {
			delete(doc, field)
			return
		}
		if len(vals) == 1 {
			doc[field] = vals[0]
		} else {
			cp := make([]any, len(vals))
			copy(cp, vals)
			doc[field] = cp
		}
	})
}

// A field-only terms aggregation only reads values of that field. Keep the full
// aggregation document path for scripts, sub-aggregations and other field types.
func projectedTermsField(aggs map[string]any, idx *model.Index, pathPrefix string) string {
	if len(aggs) != 1 || pathPrefix != "" {
		return ""
	}
	for _, raw := range aggs {
		def, _ := raw.(map[string]any)
		if subAggsOf(def) != nil {
			return ""
		}
		terms, _ := def["terms"].(map[string]any)
		field, _ := terms["field"].(string)
		if _, scripted := terms["script"]; scripted || field == "" || strings.HasPrefix(field, "_") || strings.Contains(field, ".") {
			return ""
		}
		fieldDef, _ := mapping.FieldDef(idx, field)
		ft, _ := fieldDef["type"].(string)
		if ft == "keyword" || mapping.IsIntegerKind(ft) {
			return field
		}
	}
	return ""
}

func aggDocs(hits []Hit, idx *model.Index, field string) []map[string]any {
	out := make([]map[string]any, 0, len(hits))
	fieldsByIndex := map[*model.Index]map[string]aggField{}
	for _, h := range hits {
		if field != "" && h.Idx == idx {
			if d, ok := projectTermDoc(h, field); ok {
				out = append(out, d)
				continue
			}
		}
		hDoc := h.Doc
		if hDoc == nil && h.Idx != nil && h.ID != "" {
			hDoc, _ = h.Idx.DocSource(h.ID)
		}
		d := jsonv.DeepCopy(hDoc).(map[string]any)
		// only root documents read their indexed values; nested elements
		// (and documents already prepared by an outer aggregation) keep theirs
		if _, nested := hDoc["__slop_nested_ctx"]; !nested {
			if _, prepared := hDoc["__slop_id"]; !prepared {
				fields := fieldsByIndex[h.Idx]
				if fields == nil {
					fields = map[string]aggField{}
					fieldsByIndex[h.Idx] = fields
				}
				injectAliasValues(h.Idx.Mappings, "", d)
				injectAggDocValues(h, d, fields)
			}
		}
		if _, has := d["__slop_index"]; !has && h.Idx != nil {
			// the index the document came from; a search over several indices
			// passes the aggregations only the first one, and sub-aggregations
			// keep what the outer one set
			d["__slop_index"] = h.Idx
		}
		if h.ID != "" {
			d["__slop_id"] = h.ID
			d["__slop_score"] = h.Score
		}
		if len(h.Terms) > 0 {
			d["__slop_query_terms"] = h.Terms
		}
		if derived, ok := h.Idx.Mappings["derived"].(map[string]any); ok && len(derived) > 0 && h.ID != "" {
			if dv := h.Idx.DocValues[h.ID]; !dv.IsNil() {
				var buf [1]any
				for name := range derived {
					vals, ok := dv.GetInto(name, &buf)
					if !ok || len(vals) == 0 {
						continue
					}
					if _, present := mapping.FieldValue(d, name); present {
						continue
					}
					if len(vals) == 1 {
						d[name] = vals[0]
					} else {
						cp := make([]any, len(vals))
						copy(cp, vals)
						d[name] = cp
					}
				}
			}
		}
		out = append(out, d)
	}
	return out
}

func projectTermDoc(h Hit, field string) (map[string]any, bool) {
	if _, nested := h.Doc["__slop_nested_ctx"]; nested {
		return nil, false
	}
	if _, prepared := h.Doc["__slop_id"]; prepared {
		return nil, false
	}
	if field == "_index" && h.Idx != nil {
		return map[string]any{"_index": h.Idx.Name}, true
	}
	var buf [1]any
	if vals, indexed := h.Idx.DocValues[h.ID].GetInto(field, &buf); indexed {
		switch len(vals) {
		case 0:
			// Keep the usual source fallback after removing an empty indexed field.
			return nil, false
		case 1:
			return map[string]any{field: vals[0]}, true
		default:
			return map[string]any{field: vals}, true
		}
	}
	hDoc := h.Doc
	if hDoc == nil && h.Idx != nil && h.ID != "" {
		hDoc, _ = h.Idx.DocSource(h.ID)
	}
	if v, ok := mapping.FieldValue(hDoc, field); ok {
		return map[string]any{field: v}, true
	}
	return nil, true
}

// Evaluate computes the aggregations of a request (spec is the
// "aggregations" object) over hits; typed renders typed_keys names.
func Evaluate(aggs map[string]any, hits []Hit, idx *model.Index, pathPrefix string, typed bool) (map[string]any, *apierr.Error) {
	return evalAggsMode(aggs, hits, idx, pathPrefix, typed, true)
}

// CanEvaluateAllDocs reports whether aggs can be evaluated directly over all
// live documents of idx (ordinals 0..len(idx.Order)-1) without materializing
// a []Hit slice.
func CanEvaluateAllDocs(aggs map[string]any, idx *model.Index, typed bool) bool {
	if len(aggs) == 0 || idx == nil {
		return false
	}
	if canDirectIntTerms(aggs, idx) {
		return true
	}
	if prepareTermsMetrics(aggs, nil, idx, "", typed) != nil {
		return true
	}
	return canDirectMetricsSpec(aggs, idx)
}

// EvaluateAllDocs evaluates direct aggregations over all live documents of idx
// without allocating a []Hit slice. Callers check CanEvaluateAllDocs first.
func EvaluateAllDocs(aggs map[string]any, idx *model.Index, typed bool) (map[string]any, *apierr.Error) {
	if canDirectIntTerms(aggs, idx) {
		return evalDirectIntTermsAllDocs(aggs, idx, typed)
	}
	metrics := prepareTermsMetrics(aggs, nil, idx, "", typed)
	if metrics != nil {
		metrics.allDocs = true
	}
	directMetrics := metrics == nil && canDirectMetricsSpec(aggs, idx)
	out := map[string]any{}
	for name, raw := range aggs {
		def, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if strings.ContainsAny(name, "[]>") {
			return nil, &apierr.Error{Type: "parsing_exception", Status: 400,
				Reason: "Invalid aggregation name [" + name + "]. Aggregation names can contain any character except '[', ']', and '>'"}
		}
		if len(def) == 0 {
			return nil, &apierr.Error{Type: "parsing_exception", Status: 400,
				Reason: "Missing definition for aggregation [" + name + "]"}
		}
		if types := aggDefinitionTypes(def); len(types) > 1 {
			return nil, &apierr.Error{Type: "parsing_exception", Status: 400,
				Reason: "Found two aggregation type definitions in [" + name + "]: [" + types[0] + "] and [" + types[1] + "]"}
		}
		t := aggTypeOf(def)
		if isPipelineType(t) {
			continue
		}
		var res any
		var err *apierr.Error
		if metrics != nil {
			res, err = termsAgg(name, def["terms"].(map[string]any), nil, idx, "", subAggsOf(def), typed, metrics)
		} else if directMetrics {
			res, err = evalDirectMetricAgg(name, def, nil, idx, true)
		} else {
			return nil, &apierr.Error{Type: "parsing_exception", Status: 400, Reason: "unsupported direct all-docs agg"}
		}
		if err != nil {
			return nil, err
		}
		if meta, ok := def["meta"]; ok {
			if m, ok := res.(map[string]any); ok {
				m["meta"] = meta
			}
		}
		key := name
		if typed {
			if p := typedAggPrefix(def, idx, ""); p != "" {
				key = p + "#" + name
			}
		}
		out[key] = res
	}
	return out, nil
}

func evalAggsMode(aggs map[string]any, hits []Hit, idx *model.Index, pathPrefix string, typed bool, allowParent bool) (map[string]any, *apierr.Error) {
	metrics := prepareTermsMetrics(aggs, hits, idx, pathPrefix, typed)
	directMetrics := metrics == nil && canDirectMetrics(aggs, hits, idx, pathPrefix)
	var docs []map[string]any
	if metrics == nil && !directMetrics {
		docs = aggDocs(hits, idx, projectedTermsField(aggs, idx, pathPrefix))
	}
	out := map[string]any{}
	for name, raw := range aggs {
		def, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if strings.ContainsAny(name, "[]>") {
			return nil, &apierr.Error{Type: "parsing_exception", Status: 400,
				Reason: "Invalid aggregation name [" + name + "]. Aggregation names can contain any character except '[', ']', and '>'"}
		}
		if len(def) == 0 {
			return nil, &apierr.Error{Type: "parsing_exception", Status: 400,
				Reason: "Missing definition for aggregation [" + name + "]"}
		}
		if types := aggDefinitionTypes(def); len(types) > 1 {
			return nil, &apierr.Error{Type: "parsing_exception", Status: 400,
				Reason: "Found two aggregation type definitions in [" + name + "]: [" + types[0] + "] and [" + types[1] + "]"}
		}
		t := aggTypeOf(def)
		if isPipelineType(t) {
			continue
		}
		var res any
		var err *apierr.Error
		if metrics != nil {
			res, err = termsAgg(name, def["terms"].(map[string]any), nil, idx, pathPrefix, subAggsOf(def), typed, metrics)
		} else if directMetrics {
			res, err = evalDirectMetricAgg(name, def, hits, idx, false)
		} else {
			res, err = evalOneAgg(name, def, docs, idx, pathPrefix, typed)
		}
		if err != nil {
			return nil, err
		}
		if meta, ok := def["meta"]; ok {
			if m, ok := res.(map[string]any); ok {
				m["meta"] = meta
			}
		}
		key := name
		if typed {
			if p := typedAggPrefix(def, idx, pathPrefix); p != "" {
				key = p + "#" + name
			}
		}
		out[key] = res
	}
	for name, raw := range aggs {
		def, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		t := aggTypeOf(def)
		if isParentPipelineType(t) {
			if !allowParent {
				continue
			}
			if t == "bucket_script" {
				return nil, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
					Reason: "Validation Failed: 1: bucket_script aggregation [" + name + "] must be declared inside of another aggregation;"}
			}
			return nil, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
				Reason: "Validation Failed: 1: No aggregation found for path [" + bucketPathsOf(def[t].(map[string]any))[0] + "];"}
		}
		if !isSiblingPipelineType(t) {
			continue
		}
		res, err := evalSiblingPipeline(name, def[t].(map[string]any), t, out)
		if err != nil {
			return nil, err
		}
		out[name] = res
	}
	return out, nil
}

func typedAggPrefix(def map[string]any, idx *model.Index, pathPrefix string) string {
	if t, ok := def["terms"].(map[string]any); ok {
		field, _ := jsonv.ToString(t["field"])
		switch search.FieldType(idx, resolveField(field, pathPrefix)) {
		case "byte", "short", "integer", "long", "unsigned_long", "date", "date_nanos", "boolean":
			return "lterms"
		case "float", "double", "half_float", "scaled_float":
			return "dterms"
		}
		return "sterms"
	}
	if t, ok := def["rare_terms"].(map[string]any); ok {
		field, _ := jsonv.ToString(t["field"])
		switch search.FieldType(idx, resolveField(field, pathPrefix)) {
		case "byte", "short", "integer", "long", "unsigned_long", "date", "date_nanos", "boolean":
			return "lrareterms"
		case "float", "double", "half_float", "scaled_float":
			return "drareterms"
		}
		return "srareterms"
	}
	prefixes := map[string]string{
		"significant_terms": "sigsterms", "significant_text": "sigsterms",
		"multi_terms": "multi_terms", "histogram": "histogram",
		"date_histogram": "date_histogram", "auto_date_histogram": "auto_date_histogram",
		"variable_width_histogram": "variable_width_histogram",
		"range":                    "range", "date_range": "date_range", "ip_range": "ip_range",
		"filter": "filter", "filters": "filters", "missing": "missing",
		"global": "global", "nested": "nested", "composite": "composite",
		"sampler": "sampler", "diversified_sampler": "sampler",
		"reverse_nested": "reverse_nested", "adjacency_matrix": "adjacency_matrix",
		"geohash_grid": "geohash_grid", "geotile_grid": "geotile_grid",
		"geo_distance": "geo_distance", "avg": "avg", "min": "min", "max": "max",
		"sum": "sum", "stats": "stats", "cardinality": "cardinality",
		"value_count": "value_count", "percentiles": "percentiles",
		"percentile_ranks": "percentile_ranks", "extended_stats": "extended_stats",
		"weighted_avg": "weighted_avg", "top_hits": "top_hits",
		"scripted_metric": "scripted_metric", "matrix_stats": "matrix_stats",
	}
	for k, p := range prefixes {
		if _, ok := def[k]; ok {
			return p
		}
	}
	return ""
}

func aggDefinitionTypes(def map[string]any) []string {
	out := []string{}
	for k := range def {
		switch k {
		case "aggs", "aggregations", "meta":
			continue
		}
		if knownAggTypes[k] || isPipelineType(k) || isSiblingPipelineType(k) || isParentPipelineType(k) {
			out = append(out, k)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		rank := func(s string) int {
			switch s {
			case "terms":
				return 0
			case "histogram":
				return 2
			}
			return 1
		}
		return rank(out[i]) < rank(out[j])
	})
	return out
}

func subAggsOf(def map[string]any) map[string]any {
	if sub, ok := def["aggs"].(map[string]any); ok {
		return sub
	}
	if sub, ok := def["aggregations"].(map[string]any); ok {
		return sub
	}
	return nil
}

func evalOneAgg(name string, def map[string]any, docs []map[string]any, idx *model.Index, pathPrefix string, typed bool) (any, *apierr.Error) {
	if t, ok := def["terms"].(map[string]any); ok {
		return termsAgg(name, t, docs, idx, pathPrefix, subAggsOf(def), typed, nil)
	}
	if t, ok := def["significant_terms"].(map[string]any); ok {
		return significantAgg(name, t, docs, idx, pathPrefix, subAggsOf(def), typed, false)
	}
	if t, ok := def["significant_text"].(map[string]any); ok {
		return significantAgg(name, t, docs, idx, pathPrefix, subAggsOf(def), typed, true)
	}
	if t, ok := def["rare_terms"].(map[string]any); ok {
		return rareTermsAgg(name, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["date_histogram"].(map[string]any); ok {
		field, _ := jsonv.ToString(t["field"])
		return dateHistogramAgg(field, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["histogram"].(map[string]any); ok {
		field, _ := jsonv.ToString(t["field"])
		docs, field, err := scriptValueDocs(t, docs, idx, field)
		if err != nil {
			return nil, err
		}
		return histogramAgg(name, field, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["filter"].(map[string]any); ok {
		return filterAgg(t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["nested"].(map[string]any); ok {
		path, _ := jsonv.ToString(t["path"])
		return nestedAgg(path, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["reverse_nested"].(map[string]any); ok {
		path, _ := jsonv.ToString(t["path"])
		return reverseNestedAgg(name, path, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["children"].(map[string]any); ok {
		typ, _ := jsonv.ToString(t["type"])
		return childrenAgg(typ, docs, idx, subAggsOf(def), typed)
	}
	if t, ok := def["parent"].(map[string]any); ok {
		typ, _ := jsonv.ToString(t["type"])
		return parentAgg(typ, docs, idx, subAggsOf(def), typed)
	}
	if t, ok := def["avg"].(map[string]any); ok {
		if err := validateMetricParams("avg", t, commonMetricParams); err != nil {
			return nil, err
		}
		field, _ := jsonv.ToString(t["field"])
		if err := metricUnsupported(idx, field, "avg", pathPrefix); err != nil {
			return nil, err
		}
		vals, err := metricValues(t, docs, idx, pathPrefix)
		if err != nil {
			return nil, err
		}
		return metricValueObject(kahanMean(vals), len(vals) > 0, t, idx, field), nil
	}
	if t, ok := def["min"].(map[string]any); ok {
		if err := validateMetricParams("min", t, commonMetricParams); err != nil {
			return nil, err
		}
		field, _ := jsonv.ToString(t["field"])
		if err := metricUnsupported(idx, field, "min", pathPrefix); err != nil {
			return nil, err
		}
		vals, err := metricValues(t, docs, idx, pathPrefix)
		if err != nil {
			return nil, err
		}
		return metricValueObject(minF(vals), len(vals) > 0, t, idx, field), nil
	}
	if t, ok := def["max"].(map[string]any); ok {
		if err := validateMetricParams("max", t, commonMetricParams); err != nil {
			return nil, err
		}
		field, _ := jsonv.ToString(t["field"])
		if err := metricUnsupported(idx, field, "max", pathPrefix); err != nil {
			return nil, err
		}
		vals, err := metricValues(t, docs, idx, pathPrefix)
		if err != nil {
			return nil, err
		}
		return metricValueObject(maxF(vals), len(vals) > 0, t, idx, field), nil
	}
	if t, ok := def["sum"].(map[string]any); ok {
		if err := validateMetricParams("sum", t, commonMetricParams); err != nil {
			return nil, err
		}
		field, _ := jsonv.ToString(t["field"])
		if err := metricUnsupported(idx, field, "sum", pathPrefix); err != nil {
			return nil, err
		}
		vals, err := metricValues(t, docs, idx, pathPrefix)
		if err != nil {
			return nil, err
		}
		return metricValueObject(kahanSum(vals), true, t, idx, field), nil
	}
	if t, ok := def["value_count"].(map[string]any); ok {
		if err := validateMetricParams("value_count", t, commonMetricParams); err != nil {
			return nil, err
		}
		return map[string]any{"value": countValues(t, docs, idx, pathPrefix)}, nil
	}
	if t, ok := def["stats"].(map[string]any); ok {
		if err := validateMetricParams("stats", t, commonMetricParams); err != nil {
			return nil, err
		}
		return statsAgg(t, docs, idx, pathPrefix)
	}
	if t, ok := def["extended_stats"].(map[string]any); ok {
		allowed := map[string]bool{"field": true, "missing": true, "script": true, "format": true, "sigma": true}
		if err := validateMetricParams("extended_stats", t, allowed); err != nil {
			return nil, err
		}
		if v, ok := jsonv.ToFloat(t["sigma"]); ok && v < 0 {
			return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
				Reason: "Failed to parse aggregation [a]",
				CausedBy: &apierr.Error{Type: "illegal_argument_exception",
					Reason: fmt.Sprintf("[sigma] must be greater than or equal to 0. Found [%s] in [a]", formatFloatOne(v))}}
		}
		return extendedStatsAgg(t, docs, idx, pathPrefix)
	}
	if t, ok := def["cardinality"].(map[string]any); ok {
		allowed := map[string]bool{"field": true, "missing": true, "script": true, "precision_threshold": true, "format": true}
		if err := validateMetricParams("cardinality", t, allowed); err != nil {
			return nil, err
		}
		if v, ok := jsonv.ToFloat(t["precision_threshold"]); ok && v < 0 {
			return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
				Reason: "Failed to parse aggregation [a]",
				CausedBy: &apierr.Error{Type: "illegal_argument_exception",
					Reason: fmt.Sprintf("[precisionThreshold] must be greater than or equal to 0. Found [%s] in [a]", jsonv.FormatNumber(v))}}
		}
		return cardinalityAgg(t, docs, idx, pathPrefix)
	}
	if t, ok := def["percentiles"].(map[string]any); ok {
		return percentilesAgg(t, docs, idx, pathPrefix)
	}
	if t, ok := def["percentile_ranks"].(map[string]any); ok {
		return percentileRanksAgg(t, docs, idx, pathPrefix)
	}
	if t, ok := def["median_absolute_deviation"].(map[string]any); ok {
		if err := validateMetricParams("median_absolute_deviation", t, commonMetricParams); err != nil {
			return nil, err
		}
		return medianAbsoluteDeviation(t, docs, idx, pathPrefix)
	}
	if t, ok := def["weighted_avg"].(map[string]any); ok {
		allowed := map[string]bool{"value": true, "weight": true, "format": true, "missing": true}
		if err := validateMetricParams("weighted_avg", t, allowed); err != nil {
			return nil, err
		}
		return weightedAvgAgg(t, docs, idx, pathPrefix)
	}
	if t, ok := def["matrix_stats"].(map[string]any); ok {
		return matrixStatsAgg(t, docs, idx, pathPrefix)
	}
	if t, ok := def["geo_bounds"].(map[string]any); ok {
		return geoBoundsAgg(t, docs, idx, pathPrefix)
	}
	if t, ok := def["geo_centroid"].(map[string]any); ok {
		return geoCentroidAgg(t, docs, idx, pathPrefix)
	}
	if t, ok := def["top_hits"].(map[string]any); ok {
		if subAggsOf(def) != nil {
			return nil, &apierr.Error{Type: "aggregation_initialization_exception", Status: 500,
				Reason: "Aggregator [a] of type [top_hits] cannot accept sub-aggregations"}
		}
		return topHitsAgg(t, docs, idx)
	}
	if t, ok := def["scripted_metric"].(map[string]any); ok {
		return scriptedMetric(name, t, docs, idx)
	}
	if _, ok := def["missing"].(map[string]any); ok {
		t := def["missing"].(map[string]any)
		field, _ := jsonv.ToString(t["field"])
		return missingAgg(field, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["global"].(map[string]any); ok {
		if len(t) > 0 {
			return nil, &apierr.Error{Type: "parsing_exception", Status: 400, Reason: "Unknown key for a VALUE_OBJECT in [global]."}
		}
		return globalAgg(subAggsOf(def), idx, pathPrefix, typed)
	}
	if t, ok := def["filters"].(map[string]any); ok {
		return filtersAgg(name, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["range"].(map[string]any); ok {
		field, _ := jsonv.ToString(t["field"])
		docs, field, err := scriptValueDocs(t, docs, idx, field)
		if err != nil {
			return nil, err
		}
		return rangeAggSpec(name, field, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["date_range"].(map[string]any); ok {
		field, _ := jsonv.ToString(t["field"])
		return dateRangeAgg(name, field, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["ip_range"].(map[string]any); ok {
		field, _ := jsonv.ToString(t["field"])
		return ipRangeAgg(name, field, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["multi_terms"].(map[string]any); ok {
		return multiTermsAgg(name, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["composite"].(map[string]any); ok {
		return compositeAgg(name, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["geohash_grid"].(map[string]any); ok {
		return geoHashGridAgg(name, t, docs, idx, pathPrefix, subAggsOf(def), typed, false)
	}
	if t, ok := def["geotile_grid"].(map[string]any); ok {
		return geoHashGridAgg(name, t, docs, idx, pathPrefix, subAggsOf(def), typed, true)
	}
	if t, ok := def["geo_distance"].(map[string]any); ok {
		return geoDistanceAgg(name, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["adjacency_matrix"].(map[string]any); ok {
		return adjacencyMatrixAgg(name, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["sampler"].(map[string]any); ok {
		return samplerAgg(t, docs, idx, pathPrefix, subAggsOf(def), typed, false)
	}
	if t, ok := def["diversified_sampler"].(map[string]any); ok {
		return samplerAgg(t, docs, idx, pathPrefix, subAggsOf(def), typed, true)
	}
	if t, ok := def["auto_date_histogram"].(map[string]any); ok {
		field, _ := jsonv.ToString(t["field"])
		return autoDateHistogramAgg(field, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if t, ok := def["variable_width_histogram"].(map[string]any); ok {
		field, _ := jsonv.ToString(t["field"])
		return variableWidthHistogramAgg(field, t, docs, idx, pathPrefix, subAggsOf(def), typed)
	}
	if aggName := unknownAggName(def); aggName != "" {
		reason := "Unknown aggregation type [" + aggName + "]"
		if s := aggSuggestion(aggName); s != "" {
			reason += " did you mean [" + s + "]?"
		}
		return nil, &apierr.Error{Type: "parsing_exception", Status: 400, Reason: reason,
			CausedBy: &apierr.Error{Type: "named_object_not_found_exception", Reason: "[1:14] not found"}}
	}
	return map[string]any{}, nil
}

type termBucket struct {
	key     any
	kas     string
	hasKas  bool
	count   int
	docs    []map[string]any
	canon   string
	metrics []projectedMetricValue
}

// flattenTermValues gives a field's values, nested arrays flattened; a null
// is no value.
func flattenTermValues(v any) []any {
	switch t := v.(type) {
	case nil:
		return nil
	case []any:
		out := []any{}
		for _, e := range t {
			out = append(out, flattenTermValues(e)...)
		}
		return out
	}
	return []any{v}
}

func canonicalTermKey(v any) string {
	switch t := v.(type) {
	case int64:
		return "i:" + strconv.FormatInt(t, 10)
	case uint64:
		return "u:" + strconv.FormatUint(t, 10)
	case float64:
		return "f:" + strconv.FormatFloat(t, 'g', -1, 64)
	case string:
		return "s:" + t
	case bool:
		if t {
			return "b:1"
		}
		return "b:0"
	}
	return fmt.Sprintf("x:%v", v)
}

func termKeyFor(v any, ft, valueType, format string, idx *model.Index, field string) (any, string, bool, string, bool) {
	switch ft {
	case "integer", "long", "short", "byte", "unsigned_long":
		if ft == "unsigned_long" {
			switch t := v.(type) {
			case uint64:
				return t, "", false, canonicalTermKey(t), true
			case json.Number:
				if u, err := strconv.ParseUint(t.String(), 10, 64); err == nil {
					return u, "", false, canonicalTermKey(u), true
				}
			case string:
				if u, err := strconv.ParseUint(t, 10, 64); err == nil {
					return u, "", false, canonicalTermKey(u), true
				}
			}
		}
		if f, ok := jsonv.ToFloat(v); ok {
			k := int64(f)
			return k, "", false, canonicalTermKey(k), true
		}
		if valueType == "long" {
			return v, "", false, canonicalTermKey(v), true
		}
	case "float", "double", "half_float", "scaled_float":
		if f, ok := jsonv.ToFloat(v); ok {
			return f, "", false, canonicalTermKey(f), true
		}
	case "boolean":
		b := false
		switch tv := v.(type) {
		case bool:
			b = tv
		case string:
			b = tv == "true"
		default:
			if f, ok := jsonv.ToFloat(v); ok {
				b = f != 0
			}
		}
		if b {
			return int64(1), "true", true, "b:1", true
		}
		return int64(0), "false", true, "b:0", true
	case "date", "date_nanos":
		ms, ok := mapping.DateMillis(idx, field, ft, v)
		if !ok {
			return nil, "", false, "", false
		}
		kas := time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
		if format != "" {
			if layout := dates.JavaFormatToGo(format); layout != "" {
				kas = time.UnixMilli(ms).UTC().Format(layout)
			}
		}
		return ms, kas, true, canonicalTermKey(ms), true
	case "":
		if valueType == "long" {
			if f, ok := jsonv.ToFloat(v); ok {
				k := int64(f)
				return k, "", false, canonicalTermKey(k), true
			}
		}
		if s, ok := jsonv.ToString(v); ok {
			return s, "", false, canonicalTermKey(s), true
		}
	}
	if s, ok := jsonv.ToString(v); ok {
		return s, "", false, canonicalTermKey(s), true
	}
	return nil, "", false, "", false
}

func termsAgg(name string, spec map[string]any, docs []map[string]any, idx *model.Index, pathPrefix string, sub map[string]any, typed bool, metrics *termsMetricsPlan) (any, *apierr.Error) {
	allowed := map[string]bool{"field": true, "size": true, "order": true, "min_doc_count": true,
		"shard_size": true, "shard_min_doc_count": true, "include": true, "exclude": true,
		"missing": true, "value_type": true, "format": true, "script": true, "execution_hint": true,
		"collect_mode": true, "show_term_doc_count_error": true}
	for k := range spec {
		if !allowed[k] {
			return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
				Reason: "[terms] unknown field [" + k + "]"}
		}
	}
	field, _ := jsonv.ToString(spec["field"])
	resolved := resolveField(field, pathPrefix)
	ft, mapped := idx.FieldTypes[resolved]
	if !mapped && resolved != field {
		// inside a nested aggregation the mapping knows the full path
		ft, mapped = idx.FieldTypes[field]
	}
	if field == "_index" && !mapped {
		ft = "keyword"
		mapped = true
	}
	if !mapped {
		ft = ""
	}
	if field == "_ignored" && !mapped {
		reason := "Fielddata is not supported on field [_ignored] of type [_ignored]"
		return nil, &apierr.Error{Type: "search_phase_execution_exception", Status: 400, Reason: "all shards failed",
			RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason},
			CausedBy:  &apierr.Error{Type: "illegal_argument_exception", Reason: reason}}
	}
	if ft == "search_as_you_type" {
		reason := "Fielddata is not supported on field [" + field + "] of type [search_as_you_type]"
		return nil, &apierr.Error{Type: "search_phase_execution_exception", Status: 400, Reason: "all shards failed",
			RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason},
			CausedBy:  &apierr.Error{Type: "illegal_argument_exception", Reason: reason}}
	}
	if search.IsRangeFieldType(ft) {
		reason := "Field [" + field + "] of type [" + ft + "] is not supported for aggregation [terms]"
		return nil, search.AllShardsFailed("illegal_argument_exception", reason)
	}
	if ft == "text" {
		fd := false
		if def, ok := mapping.FieldDef(idx, resolved); ok {
			fd, _ = def["fielddata"].(bool)
		}
		if !fd {
			reason := "Text fields are not optimised for operations that require per-document field data like aggregations and sorting, so these operations are disabled by default. Please use a keyword field instead. Alternatively, set fielddata=true on [" + field + "] in order to load field data by uninverting the inverted index. Note that this can use significant memory."
			return nil, &apierr.Error{Type: "search_phase_execution_exception", Status: 400, Reason: "all shards failed", Phase: "query",
				RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason},
				CausedBy:  &apierr.Error{Type: "illegal_argument_exception", Reason: reason}}
		}
	}
	if def, ok := mapping.FieldDef(idx, resolved); ok {
		if dv, ok := def["doc_values"].(bool); ok && !dv {
			if err := search.CheckDocValuesLoadable(idx, resolved); err != nil {
				return nil, err
			}
		}
	}
	size := jsonv.Int(spec, "size", 10)
	if size <= 0 {
		return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
			Reason: "Failed to parse aggregation [" + name + "]",
			CausedBy: &apierr.Error{Type: "illegal_argument_exception",
				Reason: fmt.Sprintf("[size] must be greater than 0. Found [%d] in [%s]", size, name)}}
	}
	if hint, ok := jsonv.ToString(spec["execution_hint"]); ok && hint != "" && hint != "map" && hint != "global_ordinals" {
		return nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "Unknown `execution_hint`: [" + hint + "], expected any of [map, global_ordinals]"}
	}
	if mode, ok := jsonv.ToString(spec["collect_mode"]); ok && mode != "" && mode != "breadth_first" && mode != "depth_first" {
		return nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "no [collect_mode] found for value [" + mode + "]"}
	}
	valueType, _ := jsonv.ToString(spec["value_type"])
	format, _ := jsonv.ToString(spec["format"])
	missingRaw, hasMissing := spec["missing"]
	inc, hasInc := spec["include"]
	exc, hasExc := spec["exclude"]
	incRegex, excRegex, incSet, excSet, partFilter, err := termsFilters(inc, hasInc, exc, hasExc, ft, idx, resolved, valueType)
	if err != nil {
		return nil, err
	}
	if err := globalSubError(name, sub); err != nil {
		return nil, err
	}
	fieldDef, _ := mapping.FieldDef(idx, resolved)
	ignoreAbove, hasIgnoreAbove := mapping.IgnoreAboveOf(fieldDef)
	groups := map[string]*termBucket{}
	orderKeys := []string{}
	addVal := func(v any, doc map[string]any, missingUsed bool) *termBucket {
		if v == nil {
			return nil
		}
		key, kas, hasKas, canon, ok := termKeyFor(v, ft, valueType, format, idx, resolved)
		if !ok {
			return nil
		}
		if !missingUsed {
			if incRegex != nil && !incRegex.MatchString(fmt.Sprint(key)) {
				return nil
			}
			if excRegex != nil && excRegex.MatchString(fmt.Sprint(key)) {
				return nil
			}
			if incSet != nil && !incSet[canon] {
				return nil
			}
			if excSet != nil && excSet[canon] {
				return nil
			}
		}
		if partFilter != nil && !partFilter(key) {
			return nil
		}
		tb := groups[canon]
		if tb == nil {
			tb = &termBucket{key: key, kas: kas, hasKas: hasKas, canon: canon}
			groups[canon] = tb
			orderKeys = append(orderKeys, canon)
		}
		tb.count++
		if sub != nil && metrics == nil {
			tb.docs = append(tb.docs, doc)
		}
		return tb
	}
	if metrics != nil {
		metrics.collect(idx, ignoreAbove, hasIgnoreAbove, missingRaw, hasMissing, true, addVal)
	}
	scriptSpec, hasScript := spec["script"]
	var termsScript *search.CompiledScript
	joinField, _, hasJoin := search.FindJoinField(idx)
	joinType := ""
	isJoinField := false
	if hasJoin {
		if field == joinField {
			isJoinField = true
		} else if strings.HasPrefix(field, joinField+"#") {
			isJoinField = true
			joinType = strings.TrimPrefix(field, joinField+"#")
		}
	}
	for _, d := range docs {
		if isJoinField {
			id, _ := d["__slop_id"].(string)
			src, _ := idx.DocSource(id)
			if src == nil {
				src = d
			}
			name, parent := search.JoinParts(src[joinField])
			if joinType == "" {
				if name != "" {
					addVal(name, d, false)
				}
			} else if parent != "" {
				addVal(parent, d, false)
			} else if name == joinType && id != "" {
				addVal(id, d, false)
			}
			continue
		}
		var raw any
		var ok bool
		if field == "_index" && idx != nil {
			// across several indices each doc carries its own index
			if n, has := d["_index"].(string); has && n != "" {
				raw, ok = n, true
			} else {
				raw, ok = docIndex(d, idx).Name, true
			}
		} else {
			raw, ok = aggFieldValue(d, field, pathPrefix)
		}
		var vals []any
		if ok {
			vals = flattenTermValues(raw)
		}
		if !mapped && !isJoinField && !hasScript {
			// Values of unmapped fields (e.g. hidden by dynamic:false) are
			// not searchable, so aggregations must not see them.
			vals = nil
		}
		if mapped && hasIgnoreAbove && len(vals) > 0 {
			filtered := vals[:0]
			for _, v := range vals {
				if s, ok := jsonv.ScalarString(v); ok && len([]rune(s)) > ignoreAbove {
					continue
				}
				filtered = append(filtered, v)
			}
			vals = filtered
		}
		if hasScript {
			if termsScript == nil {
				cs, serr := prepareAggScript(idx, scriptSpec)
				if serr != nil {
					return nil, serr
				}
				termsScript = cs
			}
			useField := field != ""
			if useField && len(vals) == 0 {
				continue
			}
			res, serr := aggScriptRun(termsScript, idx, d, vals, useField)
			if serr != nil {
				return nil, serr
			}
			for _, r := range res {
				addVal(termsScriptKey(r, useField, valueType, termsScript.Ex != nil), d, false)
			}
			continue
		}
		if len(vals) == 0 {
			if hasMissing {
				addVal(missingRaw, d, true)
			}
			continue
		}
		for _, v := range vals {
			addVal(v, d, false)
		}
	}
	minDocCount := jsonv.Int(spec, "min_doc_count", 1)
	if minDocCount == 0 {
		var buf [1]any
		for _, docVals := range idx.DocValues {
			raw, ok := docVals.GetInto(resolved, &buf)
			if !ok {
				continue
			}
			for _, v := range raw {
				for _, e := range flattenTermValues(v) {
					key, _, _, canon, ok := termKeyFor(e, ft, valueType, format, idx, resolved)
					if !ok {
						continue
					}
					if incRegex != nil && !incRegex.MatchString(fmt.Sprint(key)) {
						continue
					}
					if excRegex != nil && excRegex.MatchString(fmt.Sprint(key)) {
						continue
					}
					if incSet != nil && !incSet[canon] {
						continue
					}
					if excSet != nil && excSet[canon] {
						continue
					}
					if partFilter != nil && !partFilter(key) {
						continue
					}
					if groups[canon] == nil {
						key2, kas, hasKas, canon2, _ := termKeyFor(e, ft, valueType, format, idx, resolved)
						groups[canon2] = &termBucket{key: key2, kas: kas, hasKas: hasKas, canon: canon2}
						orderKeys = append(orderKeys, canon2)
					}
				}
			}
		}
	}
	// Build bucket results with sub-aggs.
	bmaps := []map[string]any{}
	for _, canon := range orderKeys {
		tb := groups[canon]
		if tb.count < minDocCount {
			continue
		}
		b := map[string]any{"key": tb.key, "doc_count": tb.count}
		if tb.hasKas {
			b["key_as_string"] = tb.kas
		}
		if metrics != nil {
			for i, metric := range metrics.metrics {
				var value projectedMetricValue
				if tb.metrics != nil {
					value = tb.metrics[i]
				}
				b[metric.name] = value.result(metric, idx)
			}
		} else if sub != nil {
			subRes, e := evalAggsMode(sub, docsToHits(tb.docs, idx), idx, pathPrefix, typed, false)
			if e != nil {
				return nil, e
			}
			for sk, sv := range subRes {
				b[sk] = sv
			}
		}
		bmaps = append(bmaps, b)
	}
	bmaps, perr := applyParentPipelines(sub, bmaps, "terms", idx)
	if perr != nil {
		return nil, perr
	}
	// Ordering.
	orders, oerr := parseTermOrders(spec["order"])
	if oerr != nil {
		return nil, oerr
	}
	if len(orders) == 0 {
		orders = []termOrder{{field: "_count", desc: true}}
	}
	hasKeyOrder := false
	for _, o := range orders {
		if o.field == "_key" {
			hasKeyOrder = true
		}
	}
	if !hasKeyOrder {
		orders = append(orders, termOrder{field: "_key", desc: false})
	}
	for _, o := range orders {
		if o.field == "_count" || o.field == "_key" {
			continue
		}
		if strings.Contains(o.field, ">_count") || strings.HasPrefix(o.field, "_") {
			reason := "Invalid aggregation order path [" + o.field + "]. The provided aggregation [_count] either does not exist, or is a pipeline aggregation and cannot be used to sort the buckets."
			return nil, &apierr.Error{Type: "aggregation_execution_exception", Status: 500, Reason: reason}
		}
		first := strings.Split(o.field, ">")[0]
		first = strings.Split(first, ".")[0]
		if i := strings.Index(first, "["); i > 0 {
			first = first[:i]
		}
		def, ok := sub[first].(map[string]any)
		if !ok {
			reason := "Invalid aggregation order path [" + o.field + "]. The provided aggregation [" + first + "] either does not exist, or is a pipeline aggregation and cannot be used to sort the buckets."
			return nil, &apierr.Error{Type: "aggregation_execution_exception", Status: 500, Reason: reason}
		}
		if t := aggTypeOf(def); t == "terms" || t == "histogram" || t == "date_histogram" || t == "filter" || t == "filters" || t == "range" {
			if t == "filter" {
				// single bucket: allowed, continue into path
			} else if !strings.Contains(o.field, ">") {
				reason := "Invalid aggregation order path [" + o.field + "]. Buckets can only be sorted on a sub-aggregator path that is built out of zero or more single-bucket aggregations within the path and a final single-bucket or a metrics aggregation at the path end."
				return nil, &apierr.Error{Type: "aggregation_execution_exception", Status: 500, Reason: reason}
			}
		}
		if !strings.Contains(o.field, ".") && !strings.Contains(o.field, ">") && !strings.Contains(o.field, "[") {
			if t := aggTypeOf(def); t == "stats" || t == "extended_stats" || t == "percentiles" || t == "percentile_ranks" || t == "matrix_stats" || t == "top_hits" {
				reason := "Invalid aggregation order path [" + o.field + "]. When ordering on a multi-value metrics aggregation a metric name must be specified."
				return nil, &apierr.Error{Type: "aggregation_execution_exception", Status: 500, Reason: reason}
			}
		}
	}
	sort.SliceStable(bmaps, func(i, j int) bool {
		for _, o := range orders {
			var av, bv any
			var aok, bok bool
			if o.field == "_count" {
				av, aok = jsonv.ToFloat(bmaps[i]["doc_count"])
				bv, bok = jsonv.ToFloat(bmaps[j]["doc_count"])
			} else if o.field == "_key" {
				av, aok = bmaps[i]["key"], true
				bv, bok = bmaps[j]["key"], true
			} else {
				av, aok = termOrderValue(bmaps[i], o.field)
				bv, bok = termOrderValue(bmaps[j], o.field)
				av = singleBucketOrderValue(av)
				bv = singleBucketOrderValue(bv)
			}
			if !aok || !bok {
				if aok != bok {
					return aok
				}
				continue
			}
			if av == nil || bv == nil {
				if av == nil && bv == nil {
					continue
				}
				return bv == nil
			}
			cmp := compareAggSortValues(av, bv)
			if as, ok := av.(string); ok && o.field == "_key" {
				if bs, ok := bv.(string); ok {
					// string terms sort lexicographically, even when numeric-looking
					cmp = strings.Compare(as, bs)
					// ip terms sort by address (16 byte, IPv4-mapped), as OpenSearch does
					if ft == "ip" {
						if aa, err1 := netip.ParseAddr(as); err1 == nil {
							if ba, err2 := netip.ParseAddr(bs); err2 == nil {
								a16, b16 := aa.As16(), ba.As16()
								cmp = bytes.Compare(a16[:], b16[:])
							}
						}
					}
				}
			}
			if cmp != 0 {
				if o.desc {
					return cmp > 0
				}
				return cmp < 0
			}
		}
		return false
	})
	sumOther := 0
	if len(bmaps) > size {
		for _, b := range bmaps[size:] {
			dc, _ := jsonv.ToFloat(b["doc_count"])
			sumOther += int(dc)
		}
		bmaps = bmaps[:size]
	}
	showErr, _ := spec["show_term_doc_count_error"].(bool)
	buckets := []any{}
	for _, b := range bmaps {
		if showErr {
			b["doc_count_error_upper_bound"] = 0
		}
		if f, ok := b["key"].(float64); ok && !math.IsInf(f, 0) && !math.IsNaN(f) {
			b["key"] = jsonv.Float(f) // a double term is written as a Java double
		}
		buckets = append(buckets, b)
	}
	return map[string]any{"doc_count_error_upper_bound": 0, "sum_other_doc_count": sumOther, "buckets": buckets}, nil
}

type termOrder struct {
	field string
	desc  bool
}

func parseTermOrders(raw any) ([]termOrder, *apierr.Error) {
	out := []termOrder{}
	add := func(v any) *apierr.Error {
		switch t := v.(type) {
		case map[string]any:
			for k, dirRaw := range t {
				dir, _ := jsonv.ToString(dirRaw)
				if dir != "asc" && dir != "desc" {
					return &apierr.Error{Type: "parsing_exception", Status: 400,
						Reason: "Unknown order direction [" + dir + "]"}
				}
				out = append(out, termOrder{field: k, desc: dir == "desc"})
			}
		case string:
			dir := t
			if dir != "asc" && dir != "desc" {
				return &apierr.Error{Type: "parsing_exception", Status: 400,
					Reason: "Unknown order direction [" + dir + "]"}
			}
			out = append(out, termOrder{field: "_count", desc: dir == "desc"})
		}
		return nil
	}
	switch t := raw.(type) {
	case nil:
	case []any:
		for _, e := range t {
			if err := add(e); err != nil {
				return nil, err
			}
		}
	default:
		if err := add(t); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func singleBucketOrderValue(v any) any {
	switch m := v.(type) {
	case map[string]any:
		if _, hasBuckets := m["buckets"]; !hasBuckets {
			if dc, ok := m["doc_count"]; ok {
				return dc
			}
		}
	case ojson.Object:
		if _, hasBuckets := orderedGet(m, "buckets"); !hasBuckets {
			if dc, ok := orderedGet(m, "doc_count"); ok {
				return dc
			}
		}
	}
	return v
}

func termOrderValue(b map[string]any, path string) (any, bool) {
	parts := strings.Split(path, ">")
	cur := any(b)
	for i, part := range parts {
		if i == len(parts)-1 {
			return metricAtPath(cur, part)
		}
		first := part
		rest := ""
		if j := strings.Index(part, "."); j >= 0 {
			first, rest = part[:j], part[j+1:]
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := m[first]
		if !ok {
			return nil, false
		}
		if rest != "" {
			return metricAtPath(v, rest)
		}
		cur = v
	}
	return nil, false
}

func termsFilters(inc any, hasInc bool, exc any, hasExc bool, ft string, idx *model.Index, field, valueType string) (*regexp.Regexp, *regexp.Regexp, map[string]bool, map[string]bool, func(any) bool, *apierr.Error) {
	var incRe, excRe *regexp.Regexp
	var incSet, excSet map[string]bool
	var partFilter func(any) bool
	if hasInc {
		if obj, ok := inc.(map[string]any); ok {
			part := jsonv.Int(obj, "partition", -1)
			num := jsonv.Int(obj, "num_partitions", -1)
			if part < 0 {
				return nil, nil, nil, nil, nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: "Missing [partition] parameter for partition-based include"}
			}
			if num <= 0 {
				return nil, nil, nil, nil, nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: "Missing [num_partitions] parameter for partition-based include"}
			}
			partFilter = func(v any) bool {
				var h int32
				switch k := v.(type) {
				case int64:
					h = int32(bitMix64(uint64(k)))
				case float64:
					h = int32(bitMix64(math.Float64bits(k)))
				default:
					h = murmur3.Sum32([]byte(fmt.Sprint(v)), 31)
				}
				return int((int64(h)%int64(num)+int64(num))%int64(num)) == part
			}
		}
	}
	compile := func(raw any) (*regexp.Regexp, map[string]bool, *apierr.Error) {
		switch t := raw.(type) {
		case string:
			if t == "[[" {
				return nil, nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: "expected ']' at position 2"}
			}
			re, err := regexp.Compile("^(?:" + t + ")$")
			if err != nil {
				return nil, nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: err.Error()}
			}
			return re, nil, nil
		case []any:
			set := map[string]bool{}
			for _, e := range t {
				_, _, _, canon, ok := termKeyFor(e, ft, valueType, "", idx, field)
				if ok {
					set[canon] = true
				}
			}
			return nil, set, nil
		}
		return nil, nil, nil
	}
	if hasInc {
		if _, isObj := inc.(map[string]any); !isObj {
			var e *apierr.Error
			incRe, incSet, e = compile(inc)
			if e != nil {
				return nil, nil, nil, nil, nil, e
			}
		}
	}
	if hasExc {
		var e *apierr.Error
		excRe, excSet, e = compile(exc)
		if e != nil {
			return nil, nil, nil, nil, nil, e
		}
	}
	return incRe, excRe, incSet, excSet, partFilter, nil
}

func bitMix64(v uint64) uint64 {
	v = (v ^ (v >> 32)) * 5536775847593249645
	v = (v ^ (v >> 29)) * 18163797613775837673
	v ^= v >> 32
	return v
}

// termsScriptKey converts a terms script value to a bucket key: without a
// value_type, script values are terms (strings, Java formatting); value
// scripts keep the numeric type of the field.
func termsScriptKey(r any, valueScript bool, valueType string, expression bool) any {
	if dv, ok := r.(*painless.DocValues); ok {
		r = dv.Values
	}
	if valueScript || valueType != "" {
		if painless.IsNumber(r) {
			if valueScript {
				return painless.F64(r)
			}
			return painless.ToJSON(r)
		}
		return painless.ToJSON(r)
	}
	if painless.IsNumber(r) || expression {
		return painless.ToString(r)
	}
	if s, ok := r.(string); ok {
		return s
	}
	return painless.ToString(r)
}

func sameWall(ms int64, loc *time.Location, y int, mo time.Month, d, hh, mm int) bool {
	t := time.UnixMilli(ms).In(loc)
	ty, tmo, td := t.Date()
	th, tm, _ := t.Clock()
	return ty == y && tmo == mo && td == d && th == hh && tm == mm
}

func calendarBucketStart(ms int64, unit string, loc *time.Location) int64 {
	t := time.UnixMilli(ms).In(loc)
	y, mo, d := t.Date()
	hh, mm, _ := t.Clock()
	switch unit {
	case "year":
		mo, d, hh, mm = 1, 1, 0, 0
	case "quarter":
		q := (int(mo)-1)/3*3 + 1
		mo, d, hh, mm = time.Month(q), 1, 0, 0
	case "month":
		d, hh, mm = 1, 0, 0
	case "week":
		wd := int(t.Weekday())
		if wd == 0 {
			wd = 7
		}
		base := time.Date(y, mo, d-(wd-1), 0, 0, 0, 0, time.UTC)
		y, mo, d = base.Date()
		hh, mm = 0, 0
	case "day":
		hh, mm = 0, 0
	case "hour":
		mm = 0
	case "minute":
	}
	wall := time.Date(y, mo, d, hh, mm, 0, 0, time.UTC)
	_, off := t.Zone()
	cand := wall.UnixMilli() - int64(off)*1000
	if sameWall(cand, loc, y, mo, d, hh, mm) {
		return cand
	}
	return time.Date(y, mo, d, hh, mm, 0, 0, loc).UnixMilli()
}

func addCalendarUnit(ms int64, unit string, loc *time.Location) int64 {
	t := time.UnixMilli(ms).In(loc)
	y, mo, d := t.Date()
	hh, mm, _ := t.Clock()
	switch unit {
	case "year":
		y++
	case "quarter":
		mo += 3
	case "month":
		mo++
	case "week":
		d += 7
	case "day":
		d++
	case "hour":
		return ms + 3600*1000
	case "minute":
		return ms + 60*1000
	}
	return time.Date(y, mo, d, hh, mm, 0, 0, loc).UnixMilli()
}

func parseCalendarUnit(s string) (string, bool) {
	switch s {
	case "minute", "1m":
		return "minute", true
	case "hour", "1h":
		return "hour", true
	case "day", "1d":
		return "day", true
	case "week", "1w":
		return "week", true
	case "month", "1M":
		return "month", true
	case "quarter", "1q":
		return "quarter", true
	case "year", "1y":
		return "year", true
	}
	return "", false
}

func parseFixedInterval(s string) (int64, bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(s[:i], 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	unit := s[i:]
	switch unit {
	case "ms":
		return n, true
	case "s":
		return n * 1000, true
	case "m":
		return n * 60 * 1000, true
	case "h":
		return n * 3600 * 1000, true
	case "d":
		return n * 86400 * 1000, true
	}
	return 0, false
}

func formatDateHistKey(ms int64, format string, loc *time.Location, withZone bool) string {
	if format == "epoch_millis" {
		return strconv.FormatInt(ms, 10)
	}
	if format == "epoch_second" {
		return strconv.FormatInt(ms/1000, 10)
	}
	named := map[string]string{
		"strict_date": "2006-01-02", "basic_date": "20060102",
		"strict_date_optional_time": "", "date_optional_time": "",
		"date_time":        "2006-01-02T15:04:05.000Z07:00",
		"strict_date_time": "2006-01-02T15:04:05.000Z07:00",
	}
	t := time.UnixMilli(ms).In(loc)
	if layout, ok := named[format]; ok && layout != "" {
		return t.Format(layout)
	}
	if format != "" {
		if layout := dates.JavaFormatToGo(format); layout != "" {
			return t.Format(layout)
		}
	}
	if withZone {
		if loc == time.UTC {
			return t.UTC().Format("2006-01-02T15:04:05.000Z")
		}
		return t.Format("2006-01-02T15:04:05.000Z07:00")
	}
	return t.Format("2006-01-02T15:04:05.000Z")
}

func dateHistogramAgg(field string, spec map[string]any, docs []map[string]any, idx *model.Index, pathPrefix string, sub map[string]any, typed bool) (any, *apierr.Error) {
	resolved := resolveField(field, pathPrefix)
	ft, _ := idx.FieldTypes[resolved]
	if ft == "keyword" || ft == "text" || ft == "ip" || ft == "boolean" {
		return nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "Field [" + field + "] of type [" + ft + "] is not supported for aggregation [date_histogram]"}
	}
	calRaw, hasCal := spec["calendar_interval"]
	fixedRaw, hasFixed := spec["fixed_interval"]
	intervalRaw, hasInterval := spec["interval"]
	if hasCal && hasFixed {
		return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
			Reason: "Failed to parse aggregation [x]",
			CausedBy: &apierr.Error{Type: "illegal_argument_exception",
				Reason: "Cannot use [fixed_interval] with [calendar_interval] configuration option."}}
	}
	unit := ""
	var fixedMs int64
	isFixed := false
	if hasCal {
		s, _ := jsonv.ToString(calRaw)
		u, ok := parseCalendarUnit(s)
		if !ok {
			return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
				Reason: "Failed to parse aggregation [x]",
				CausedBy: &apierr.Error{Type: "illegal_argument_exception",
					Reason: "The supplied interval [" + s + "] could not be parsed as a calendar interval."}}
		}
		unit = u
	} else if hasFixed {
		s, _ := jsonv.ToString(fixedRaw)
		ms, ok := parseFixedInterval(s)
		if !ok {
			return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
				Reason: "Failed to parse aggregation [x]",
				CausedBy: &apierr.Error{Type: "illegal_argument_exception",
					Reason: "failed to parse setting [date_histogram.fixedInterval] with value [" + s + "] as a time value: unit is missing or unrecognized"}}
		}
		fixedMs = ms
		isFixed = true
	} else if hasInterval {
		s, _ := jsonv.ToString(intervalRaw)
		if u, ok := parseCalendarUnit(s); ok && (u == "month" || u == "quarter" || u == "year" || u == "week") {
			unit = u
		} else if ms, ok := parseFixedInterval(s); ok {
			fixedMs = ms
			isFixed = true
		} else if u, ok := parseCalendarUnit(s); ok {
			unit = u
		} else {
			return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
				Reason: "Failed to parse aggregation [x]",
				CausedBy: &apierr.Error{Type: "illegal_argument_exception",
					Reason: "The supplied interval [" + s + "] could not be parsed as a calendar interval."}}
		}
	} else {
		return nil, &apierr.Error{Type: "parsing_exception", Status: 400,
			Reason: "Invalid interval specified, must be non-null and non-empty"}
	}
	tz, _ := jsonv.ToString(spec["time_zone"])
	z, terr := aggZone(spec, "date_histogram")
	if terr != nil {
		return nil, terr
	}
	loc := z.Location()
	offsetMs := int64(0)
	if offRaw, ok := spec["offset"]; ok {
		if s, ok := jsonv.ToString(offRaw); ok {
			offsetMs = parseDateOffsetMillis(s)
		}
	}
	format, _ := jsonv.ToString(spec["format"])
	keyed, _ := spec["keyed"].(bool)
	minDocCount := jsonv.Int(spec, "min_doc_count", 0)
	hasKeyString := true
	switch ft {
	case "byte", "short", "integer", "long", "unsigned_long", "float", "double", "half_float", "scaled_float":
		hasKeyString = false
	}
	missing, hasMissing := spec["missing"]
	var missingMs int64
	if hasMissing {
		var ok bool
		missingMs, ok = parseDateHistBound(missing, ft, idx, resolved, format)
		if !ok {
			return nil, &apierr.Error{Type: "parse_exception", Status: 400,
				Reason: "failed to parse date field [" + fmt.Sprint(missing) + "]"}
		}
	}
	startFor := func(ms int64) int64 {
		shifted := ms - offsetMs
		if !isFixed {
			return tzBucketStart(shifted, 0, unit, z) + offsetMs
		}
		return tzBucketStart(shifted, fixedMs, "", z) + offsetMs
	}
	counts := map[int64]int{}
	group := map[int64][]map[string]any{}
	for _, d := range docs {
		v, ok := aggFieldValue(d, field, pathPrefix)
		if !ok {
			if !hasMissing {
				continue
			}
			v = missingMs
		}
		ms, ok := mapping.DateMillis(idx, resolved, ft, v)
		if !ok {
			continue
		}
		k := startFor(ms)
		counts[k]++
		group[k] = append(group[k], d)
	}
	keys := []int64{}
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	// extended / hard bounds
	parseBound := func(raw any) (int64, bool) {
		return parseDateHistBound(raw, ft, idx, resolved, format)
	}
	var extMin, extMax int64
	var hasExtMin, hasExtMax bool
	if eb, ok := spec["extended_bounds"].(map[string]any); ok && minDocCount == 0 {
		if v, ok := eb["min"]; ok {
			if ms, ok := parseBound(v); ok {
				extMin, hasExtMin = startFor(ms), true
			}
		}
		if v, ok := eb["max"]; ok {
			if ms, ok := parseBound(v); ok {
				extMax, hasExtMax = startFor(ms), true
			}
		}
	}
	var hardMin, hardMax int64
	var hasHardMin, hasHardMax bool
	if hb, ok := spec["hard_bounds"].(map[string]any); ok {
		if v, ok := hb["min"]; ok {
			ms, ok := parseBound(v)
			if !ok {
				return nil, &apierr.Error{Type: "parse_exception", Status: 400,
					Reason: "failed to parse date field [" + fmt.Sprint(v) + "]"}
			}
			hardMin, hasHardMin = startFor(ms), true
		}
		if v, ok := hb["max"]; ok {
			ms, ok := parseBound(v)
			if !ok {
				return nil, &apierr.Error{Type: "parse_exception", Status: 400,
					Reason: "failed to parse date field [" + fmt.Sprint(v) + "]"}
			}
			hardMax, hasHardMax = startFor(ms), true
		}
	}
	if minDocCount == 0 {
		lo, hi := int64(0), int64(0)
		have := false
		if len(keys) > 0 {
			lo, hi = keys[0], keys[len(keys)-1]
			have = true
		}
		if hasExtMin {
			lo = extMin
			have = true
		}
		if hasExtMax {
			hi = extMax
			have = true
		}
		if have {
			all := []int64{}
			for k := lo; ; {
				if hasHardMin && k < hardMin {
				} else if hasHardMax && k >= hardMax {
				} else {
					all = append(all, k)
				}
				if k >= hi {
					break
				}
				var next int64
				if isFixed {
					next = tzNextKey(k-offsetMs, fixedMs, "", z) + offsetMs
				} else {
					next = tzNextKey(k-offsetMs, 0, unit, z) + offsetMs
				}
				if next <= k {
					break
				}
				k = next
			}
			keys = all
		}
	} else {
		filtered := keys[:0]
		for _, k := range keys {
			if hasHardMin && k < hardMin {
				continue
			}
			if hasHardMax && k >= hardMax {
				continue
			}
			filtered = append(filtered, k)
		}
		keys = filtered
	}
	bmaps := []map[string]any{}
	for _, k := range keys {
		b := map[string]any{"key": k, "doc_count": counts[k]}
		if hasKeyString {
			b["key_as_string"] = formatDateHistKey(k, format, loc, tz != "")
		}
		if sub != nil {
			subRes, err := evalAggsMode(sub, docsToHits(group[k], idx), idx, pathPrefix, typed, false)
			if err != nil {
				return nil, err
			}
			for sk, sv := range subRes {
				b[sk] = sv
			}
		}
		bmaps = append(bmaps, b)
	}
	bmaps, err := applyParentPipelines(sub, bmaps, "date_histogram", idx)
	if err != nil {
		return nil, err
	}
	orders, oerr := parseTermOrders(spec["order"])
	if oerr != nil {
		return nil, oerr
	}
	if len(orders) > 0 {
		hasKey := false
		for _, o := range orders {
			if o.field == "_key" {
				hasKey = true
			}
		}
		if !hasKey {
			orders = append(orders, termOrder{field: "_key", desc: false})
		}
		sort.SliceStable(bmaps, func(i, j int) bool {
			for _, o := range orders {
				var av, bv any
				var aok, bok bool
				switch o.field {
				case "_count":
					av, aok = jsonv.ToFloat(bmaps[i]["doc_count"])
					bv, bok = jsonv.ToFloat(bmaps[j]["doc_count"])
				case "_key":
					av, aok = jsonv.ToFloat(bmaps[i]["key"])
					bv, bok = jsonv.ToFloat(bmaps[j]["key"])
				default:
					av, aok = termOrderValue(bmaps[i], o.field)
					bv, bok = termOrderValue(bmaps[j], o.field)
					av = singleBucketOrderValue(av)
					bv = singleBucketOrderValue(bv)
				}
				if !aok || !bok {
					if aok != bok {
						return aok
					}
					continue
				}
				if av == nil || bv == nil {
					if av == nil && bv == nil {
						continue
					}
					return bv == nil
				}
				cmp := compareAggSortValues(av, bv)
				if cmp != 0 {
					if o.desc {
						return cmp > 0
					}
					return cmp < 0
				}
			}
			return false
		})
	}
	if keyed {
		out := ojson.Object{}
		for _, b := range bmaps {
			kas, _ := jsonv.ToString(b["key_as_string"])
			out = append(out, ojson.KV{kas, b})
		}
		return map[string]any{"buckets": out}, nil
	}
	buckets := []any{}
	for _, b := range bmaps {
		buckets = append(buckets, b)
	}
	return map[string]any{"buckets": buckets}, nil
}

func parseDateOffsetMillis(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	sign := int64(1)
	if s[0] == '-' {
		sign = -1
		s = s[1:]
	} else if s[0] == '+' {
		s = s[1:]
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	n, _ := strconv.ParseInt(s[:i], 10, 64)
	unit := s[i:]
	switch unit {
	case "ms":
		return sign * n
	case "s":
		return sign * n * 1000
	case "m":
		return sign * n * 60 * 1000
	case "h":
		return sign * n * 3600 * 1000
	case "d":
		return sign * n * 86400 * 1000
	}
	return 0
}

func parseDateHistBound(v any, ft string, idx *model.Index, field, format string) (int64, bool) {
	switch t := v.(type) {
	case int64:
		return t, true
	case uint64:
		return int64(t), true
	case float64:
		return int64(t), true
	case json.Number:
		n, err := t.Int64()
		return n, err == nil
	}
	s, ok := jsonv.ToString(v)
	if !ok {
		return 0, false
	}
	def, _ := mapping.FieldDef(idx, field)
	if format != "" {
		def = map[string]any{"type": "date", "format": format}
	}
	if ft == "date" || ft == "date_nanos" || ft == "" {
		return dates.ParseAny(def, s)
	}
	if ms, ok := dates.ParseAny(def, s); ok {
		return ms, true
	}
	return 0, false
}

func histogramAgg(name, field string, spec map[string]any, docs []map[string]any, idx *model.Index, pathPrefix string, sub map[string]any, typed bool) (any, *apierr.Error) {
	resolved := resolveField(field, pathPrefix)
	ft, _ := idx.FieldTypes[resolved]
	if ft == "keyword" || ft == "text" || ft == "ip" || ft == "boolean" {
		return nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "Field [" + field + "] of type [" + ft + "] is not supported for aggregation [histogram]"}
	}
	rawInterval, hasInterval := spec["interval"]
	interval, ok := jsonv.ToFloat(rawInterval)
	if !ok {
		if s, ok := jsonv.ToString(rawInterval); ok {
			interval, _ = strconv.ParseFloat(s, 64)
		}
	}
	if interval <= 0 {
		if !hasInterval || rawInterval == nil {
			return nil, &apierr.Error{Type: "parsing_exception", Status: 400,
				Reason: "interval must be positive, got: 0.0"}
		}
		return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
			Reason: "Failed to parse aggregation [" + name + "]",
			CausedBy: &apierr.Error{Type: "illegal_argument_exception",
				Reason: "[interval] must be >0 for histogram aggregation [" + name + "]"}}
	}
	offset, _ := jsonv.ToFloat(spec["offset"])
	missing, hasMissing := spec["missing"]
	keyed, _ := spec["keyed"].(bool)
	minDocCount := jsonv.Int(spec, "min_doc_count", 0)
	counts := map[float64]int{}
	group := map[float64][]map[string]any{}
	var docKeys []float64
	floatRange := ft == "float_range" || ft == "double_range"
	for _, d := range docs {
		v, ok := aggFieldValue(d, field, pathPrefix)
		if !ok {
			if !hasMissing {
				continue
			}
			v = missing
		}
		// a doc lands once in each bucket any of its values (or ranges) touch
		docKeys = histogramDocKeys(v, interval, offset, floatRange, docKeys[:0])
		for _, key := range docKeys {
			counts[key]++
			group[key] = append(group[key], d)
		}
	}
	keys := []float64{}
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Float64s(keys)
	var hardMin, hardMax float64
	var hasHardMin, hasHardMax bool
	if hb, ok := spec["hard_bounds"].(map[string]any); ok {
		hardMin, hasHardMin = jsonv.ToFloat(hb["min"])
		hardMax, hasHardMax = jsonv.ToFloat(hb["max"])
	}
	if minDocCount == 0 {
		lo, hi := float64(0), float64(0)
		have := len(keys) > 0
		if have {
			lo, hi = keys[0], keys[len(keys)-1]
		}
		if eb, ok := spec["extended_bounds"].(map[string]any); ok {
			emin, hasMin := jsonv.ToFloat(eb["min"])
			emax, hasMax := jsonv.ToFloat(eb["max"])
			if hasMin && hasMax && emax < emin {
				return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
					Reason: "Failed to parse aggregation [" + name + "]",
					CausedBy: &apierr.Error{Type: "illegal_argument_exception",
						Reason: fmt.Sprintf("max bound [%s] must be greater than min bound [%s]", formatFloatOne(emax), formatFloatOne(emin))}}
			}
			if hasMin {
				lo = math.Floor((emin-offset)/interval)*interval + offset
				have = true
			}
			if hasMax {
				hi = math.Floor((emax-offset)/interval)*interval + offset
				have = true
			}
		}
		all := []float64{}
		if have {
			for k := lo; k <= hi+interval/2; k += interval {
				if hasHardMin && k < hardMin {
					continue
				}
				if hasHardMax && k > hardMax {
					continue
				}
				all = append(all, k)
			}
		}
		keys = all
	} else if len(keys) > 0 {
		filtered := keys[:0]
		for _, k := range keys {
			if hasHardMin && k < hardMin {
				continue
			}
			if hasHardMax && k > hardMax {
				continue
			}
			filtered = append(filtered, k)
		}
		keys = filtered
	}
	bmaps := []map[string]any{}
	for _, k := range keys {
		b := map[string]any{"key": jsonv.Float(k), "doc_count": counts[k]}
		if ft == "date" || ft == "date_nanos" || ft == "date_range" {
			b["key_as_string"] = formatDateHistKey(int64(k), "", time.UTC, true)
		}
		if sub != nil {
			subRes, err := evalAggsMode(sub, docsToHits(group[k], idx), idx, pathPrefix, typed, false)
			if err != nil {
				return nil, err
			}
			for sk, sv := range subRes {
				b[sk] = sv
			}
		}
		bmaps = append(bmaps, b)
	}
	bmaps, err := applyParentPipelines(sub, bmaps, "histogram", idx)
	if err != nil {
		return nil, err
	}
	orders, oerr := parseTermOrders(spec["order"])
	if oerr != nil {
		return nil, oerr
	}
	if len(orders) > 0 {
		sort.SliceStable(bmaps, func(i, j int) bool {
			for _, o := range orders {
				var av, bv any
				var aok, bok bool
				switch o.field {
				case "_count":
					av, aok = jsonv.ToFloat(bmaps[i]["doc_count"])
					bv, bok = jsonv.ToFloat(bmaps[j]["doc_count"])
				case "_key":
					av, aok = jsonv.ToFloat(bmaps[i]["key"])
					bv, bok = jsonv.ToFloat(bmaps[j]["key"])
				default:
					av, aok = termOrderValue(bmaps[i], o.field)
					bv, bok = termOrderValue(bmaps[j], o.field)
					av = singleBucketOrderValue(av)
					bv = singleBucketOrderValue(bv)
				}
				if !aok || !bok {
					if aok != bok {
						return aok
					}
					continue
				}
				if av == nil || bv == nil {
					if av == nil && bv == nil {
						continue
					}
					return bv == nil
				}
				cmp := compareAggSortValues(av, bv)
				if cmp != 0 {
					if o.desc {
						return cmp > 0
					}
					return cmp < 0
				}
			}
			return false
		})
	}
	if keyed {
		out := ojson.Object{}
		for _, b := range bmaps {
			f, _ := jsonv.ToFloat(b["key"])
			out = append(out, ojson.KV{rangeKeyNumber(f), b})
		}
		return map[string]any{"buckets": out}, nil
	}
	buckets := []any{}
	for _, b := range bmaps {
		buckets = append(buckets, b)
	}
	return map[string]any{"buckets": buckets}, nil
}

func relativizeQuery(v any, prefix string) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			nk := k
			if strings.HasPrefix(k, prefix+".") {
				nk = strings.TrimPrefix(k, prefix+".")
			}
			if k == "field" {
				if str, ok := val.(string); ok && strings.HasPrefix(str, prefix+".") {
					out[k] = strings.TrimPrefix(str, prefix+".")
					continue
				}
			}
			if k == "fields" {
				if arr, ok := val.([]any); ok {
					na := make([]any, len(arr))
					for i, e := range arr {
						if str, ok := e.(string); ok && strings.HasPrefix(str, prefix+".") {
							na[i] = strings.TrimPrefix(str, prefix+".")
						} else {
							na[i] = e
						}
					}
					out[k] = na
					continue
				}
			}
			out[nk] = relativizeQuery(val, prefix)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = relativizeQuery(e, prefix)
		}
		return out
	}
	return v
}

func filterAgg(spec map[string]any, docs []map[string]any, idx *model.Index, pathPrefix string, sub map[string]any, typed bool) (any, *apierr.Error) {
	if pathPrefix != "" {
		spec = relativizeQuery(spec, pathPrefix).(map[string]any)
	}
	filtered := []map[string]any{}
	for _, d := range docs {
		ok, _, err := search.EvalQuery(idx, spec, d)
		if err != nil {
			return nil, err
		}
		if ok {
			filtered = append(filtered, d)
		}
	}
	out := map[string]any{"doc_count": len(filtered)}
	if sub != nil {
		subRes, err := Evaluate(sub, docsToHits(filtered, idx), idx, pathPrefix, typed)
		if err != nil {
			return nil, err
		}
		for k, v := range subRes {
			out[k] = v
		}
	}
	return out, nil
}

type nestedCtx struct {
	rootID    string
	ancestors map[string]map[string]any
}

func nestedAgg(path string, docs []map[string]any, idx *model.Index, pathPrefix string, sub map[string]any, typed bool) (any, *apierr.Error) {
	rel := path
	if pathPrefix != "" && strings.HasPrefix(path, pathPrefix+".") {
		rel = strings.TrimPrefix(path, pathPrefix+".")
	} else if pathPrefix != "" && path == pathPrefix {
		rel = ""
	}
	parts := []string{}
	if rel != "" {
		parts = strings.Split(rel, ".")
	}
	var elements []map[string]any
	for _, d := range docs {
		rootID, _ := d["__slop_id"].(string)
		ancestors := map[string]map[string]any{}
		if old, ok := d["__slop_nested_ctx"].(*nestedCtx); ok {
			if rootID == "" {
				rootID = old.rootID
			}
			for k, v := range old.ancestors {
				ancestors[k] = v
			}
		}
		if pathPrefix != "" {
			ancestors[pathPrefix] = d
		}
		walkNested(d, parts, pathPrefix, ancestors, rootID, &elements)
	}
	res := map[string]any{"doc_count": len(elements)}
	if sub != nil {
		subRes, err := Evaluate(sub, docsToHits(elements, idx), idx, path, typed)
		if err != nil {
			return nil, err
		}
		for sk, sv := range subRes {
			res[sk] = sv
		}
	}
	return res, nil
}

func walkNested(cur any, parts []string, full string, ancestors map[string]map[string]any, rootID string, out *[]map[string]any) {
	switch t := cur.(type) {
	case []any:
		for _, e := range t {
			na := ancestors
			if m, ok := e.(map[string]any); ok && full != "" {
				na = map[string]map[string]any{}
				for k, av := range ancestors {
					na[k] = av
				}
				na[full] = m
			}
			walkNested(e, parts, full, na, rootID, out)
		}
	case map[string]any:
		if len(parts) == 0 {
			cp, ok := jsonv.DeepCopy(t).(map[string]any)
			if !ok {
				cp = t
			}
			cp["__slop_nested_ctx"] = &nestedCtx{rootID: rootID, ancestors: ancestors}
			if rootID != "" {
				cp["__slop_id"] = rootID
			}
			*out = append(*out, cp)
			return
		}
		v, ok := t[parts[0]]
		if !ok {
			return
		}
		full2 := parts[0]
		if full != "" {
			full2 = full + "." + parts[0]
		}
		na := map[string]map[string]any{}
		for k, av := range ancestors {
			na[k] = av
		}
		walkNested(v, parts[1:], full2, na, rootID, out)
	}
}

func reverseNestedAgg(name, path string, docs []map[string]any, idx *model.Index, pathPrefix string, sub map[string]any, typed bool) (any, *apierr.Error) {
	selected := []map[string]any{}
	seen := map[string]bool{}
	sawCtx := false
	for _, d := range docs {
		ctx, ok := d["__slop_nested_ctx"].(*nestedCtx)
		if !ok {
			continue
		}
		sawCtx = true
		if path == "" {
			if ctx.rootID == "" || seen["r:"+ctx.rootID] {
				continue
			}
			rootDoc, ok := idx.DocSource(ctx.rootID)
			if !ok {
				continue
			}
			cp, ok := jsonv.DeepCopy(rootDoc).(map[string]any)
			if !ok {
				continue
			}
			cp["__slop_id"] = ctx.rootID
			selected = append(selected, cp)
			seen["r:"+ctx.rootID] = true
			continue
		}
		obj, ok := ctx.ancestors[path]
		if !ok {
			continue
		}
		key := ctx.rootID + "|" + fmt.Sprintf("%p", obj)
		if seen[key] {
			continue
		}
		cp, ok := jsonv.DeepCopy(obj).(map[string]any)
		if !ok {
			continue
		}
		cp["__slop_id"] = ctx.rootID
		// still a nested object: it keeps the context of the objects it sits in
		up := map[string]map[string]any{}
		for k, av := range ctx.ancestors {
			if k == path || strings.HasPrefix(path, k+".") {
				up[k] = av
			}
		}
		cp["__slop_nested_ctx"] = &nestedCtx{rootID: ctx.rootID, ancestors: up}
		selected = append(selected, cp)
		seen[key] = true
	}
	if !sawCtx {
		if pathPrefix == "" {
			return nil, &apierr.Error{Type: "parsing_exception", Status: 400,
				Reason: "Reverse nested aggregation [" + name + "] can only be used inside a [nested] aggregation"}
		}
	}
	res := map[string]any{"doc_count": len(selected)}
	if sub != nil {
		pp := path
		subRes, err := Evaluate(sub, docsToHits(selected, idx), idx, pp, typed)
		if err != nil {
			return nil, err
		}
		for sk, sv := range subRes {
			res[sk] = sv
		}
	}
	return res, nil
}

func sumOf(vals []float64) float64 {
	s := 0.0
	for _, v := range vals {
		s += v
	}
	return s
}

func minOf(vals []float64) any {
	if len(vals) == 0 {
		return nil
	}
	m := vals[0]
	for _, v := range vals {
		if v < m {
			m = v
		}
	}
	return m
}

func maxOf(vals []float64) any {
	if len(vals) == 0 {
		return nil
	}
	m := vals[0]
	for _, v := range vals {
		if v > m {
			m = v
		}
	}
	return m
}

func docsToHits(docs []map[string]any, idx *model.Index) []Hit {
	out := make([]Hit, 0, len(docs))
	for _, d := range docs {
		id, _ := d["__slop_id"].(string)
		score, _ := jsonv.ToFloat(d["__slop_score"])
		terms, _ := d["__slop_query_terms"].([]string)
		out = append(out, Hit{Idx: idx, ID: id, Doc: d, Score: score, Terms: terms})
	}
	return out
}

// histogramDocKeys appends to keys, once each, the histogram buckets a field
// value touches: one per number, every bucket a range value spans.
func histogramDocKeys(v any, interval, offset float64, floatRange bool, keys []float64) []float64 {
	switch t := v.(type) {
	case []any:
		for _, e := range t {
			keys = histogramDocKeys(e, interval, offset, floatRange, keys)
		}
	case map[string]any:
		lo, okLo := histRangeBound(t, "gte", "gt", true, floatRange)
		hi, okHi := histRangeBound(t, "lte", "lt", false, floatRange)
		if okLo && okHi && hi >= lo {
			start := int64(math.Floor((lo - offset) / interval))
			end := int64(math.Floor((hi - offset) / interval))
			for i := start; i <= end; i++ {
				keys = appendKeyOnce(keys, float64(i)*interval+offset)
			}
		}
	default:
		if f, ok := jsonv.ToFloat(v); ok {
			keys = appendKeyOnce(keys, math.Floor((f-offset)/interval)*interval+offset)
		}
	}
	return keys
}

func appendKeyOnce(keys []float64, k float64) []float64 {
	if slices.Contains(keys, k) {
		return keys
	}
	return append(keys, k)
}

// histRangeBound reads a range field value's lower (up) or upper bound as an
// inclusive value. Like OpenSearch, an exclusive gt/lt bound moves one step
// inward: one unit for integer and date ranges, one ulp for float ranges.
func histRangeBound(r map[string]any, incl, excl string, up, floatRange bool) (float64, bool) {
	if v, ok := r[incl]; ok && v != nil {
		return jsonv.ToFloat(v)
	}
	v, ok := r[excl]
	if !ok || v == nil {
		return 0, false
	}
	f, ok := jsonv.ToFloat(v)
	if !ok {
		return 0, false
	}
	switch {
	case floatRange && up:
		return math.Nextafter(f, math.Inf(1)), true
	case floatRange:
		return math.Nextafter(f, math.Inf(-1)), true
	case up:
		return f + 1, true
	}
	return f - 1, true
}

// docIndex is the index a prepared aggregation document came from, or idx.
func docIndex(d map[string]any, idx *model.Index) *model.Index {
	if di, ok := d["__slop_index"].(*model.Index); ok && di != nil {
		return di
	}
	return idx
}

// FielddataFailureReason reports why the aggregation cannot load field data
// from idx. The multi-index path also checks text fields alongside doc values.
func FielddataFailureReason(spec map[string]any, idx *model.Index, includeText bool) string {
	for _, raw := range spec {
		agg, _ := raw.(map[string]any)
		for kind, body := range agg {
			b, _ := body.(map[string]any)
			switch kind {
			case "aggs", "aggregations":
				if reason := FielddataFailureReason(b, idx, includeText); reason != "" {
					return reason
				}
				continue
			case "meta", "significant_text":
				// significant_text reads the text itself
				continue
			case "multi_terms":
				if terms, ok := b["terms"].([]any); ok {
					for _, item := range terms {
						if m, ok := item.(map[string]any); ok {
							if field, _ := m["field"].(string); field != "" {
								if reason := fieldFielddataFailure(field, idx, includeText); reason != "" {
									return reason
								}
							}
						}
					}
				}
				continue
			case "composite":
				if sources, ok := b["sources"].([]any); ok {
					for _, src := range sources {
						if sm, ok := src.(map[string]any); ok {
							for _, sdef := range sm {
								if dm, ok := sdef.(map[string]any); ok {
									for _, inner := range dm {
										if im, ok := inner.(map[string]any); ok {
											if field, _ := im["field"].(string); field != "" {
												if reason := fieldFielddataFailure(field, idx, includeText); reason != "" {
													return reason
												}
											}
										}
									}
								}
							}
						}
					}
				}
				continue
			}
			field, _ := b["field"].(string)
			if field == "" {
				continue
			}
			if reason := fieldFielddataFailure(field, idx, includeText); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func fieldFielddataFailure(field string, idx *model.Index, includeText bool) string {
	def, ok := mapping.FieldDef(idx, field)
	if !ok {
		return ""
	}
	ft, _ := def["type"].(string)
	text := search.TextLikeTypes[ft]
	if fd, _ := def["fielddata"].(bool); includeText && text && !fd {
		return "Text fields are not optimised for operations that require per-document field data like aggregations and sorting, so these operations are disabled by default. Please use a keyword field instead. Alternatively, set fielddata=true on [" + field + "] in order to load field data by uninverting the inverted index. Note that this can use significant memory."
	}
	if !text && def["doc_values"] == false {
		return fmt.Sprintf("Can't load fielddata on [%s] because fielddata is unsupported on fields of type [%s]. Use doc values instead.", field, ft)
	}
	return ""
}
