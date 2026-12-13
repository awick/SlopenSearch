package aggs

import (
	"fmt"
	"math"
	"strings"

	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/ojson"
	"slopensearch/internal/search"
)

func isDirectMetricKind(kind string) bool {
	switch kind {
	case "sum", "min", "max", "avg", "stats", "extended_stats", "value_count", "cardinality",
		"percentiles", "percentile_ranks":
		return true
	}
	return false
}

// canDirectMetrics reports whether every aggregation in aggs can be evaluated
// directly over hits + cached columns / idx.DocValues without allocating an
// aggDocs map per hit.
func canDirectMetrics(aggs map[string]any, hits []Hit, idx *model.Index, pathPrefix string) bool {
	if len(aggs) == 0 || pathPrefix != "" || idx == nil {
		return false
	}
	if derived, _ := idx.Mappings["derived"].(map[string]any); len(derived) != 0 {
		return false
	}
	for _, raw := range aggs {
		def, ok := raw.(map[string]any)
		if !ok || len(def) == 0 || len(subAggsOf(def)) > 0 || len(aggDefinitionTypes(def)) > 1 {
			return false
		}
		kind := aggTypeOf(def)
		if !isDirectMetricKind(kind) {
			return false
		}
		spec, ok := def[kind].(map[string]any)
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

func numericSortColumnFor(idx *model.Index, field, fieldType string, hits []Hit) *model.NumericSortColumn {
	if len(hits) == 0 || hits[0].Ordinal <= 0 {
		return nil
	}
	switch fieldType {
	case "date", "date_nanos", "byte", "short", "integer", "long":
		return idx.SortNumericColumn(field, false)
	case "double", "float", "half_float", "scaled_float":
		return idx.SortNumericColumn(field, true)
	}
	return nil
}

func visitDirectNumericValues(hits []Hit, idx *model.Index, field string, spec map[string]any, visit func(float64)) {
	def, _ := mapping.FieldDef(idx, field)
	fieldType, _ := def["type"].(string)
	missing, hasMissing := metricMissingValue(spec)
	var missingFloat float64
	hasMissingFloat := false
	if hasMissing {
		missingFloat, hasMissingFloat = numericFromRaw(idx, field, missing)
	}

	if numCol := numericSortColumnFor(idx, field, fieldType, hits); numCol != nil {
		for _, hit := range hits {
			if f, present, ok := numCol.FloatValue(hit.Ordinal - 1); ok {
				if present {
					visit(f)
				} else if hasMissingFloat {
					visit(missingFloat)
				}
				continue
			}
			visitRawNumeric(idx, field, hit, hasMissingFloat, missingFloat, visit)
		}
		return
	}

	for _, hit := range hits {
		visitRawNumeric(idx, field, hit, hasMissingFloat, missingFloat, visit)
	}
}

func visitRawNumeric(idx *model.Index, field string, hit Hit, hasMissingFloat bool, missingFloat float64, visit func(float64)) {
	raw, ok := rootAggValue(hit.Doc, idx.DocValues[hit.ID], field)
	if !ok || raw == nil {
		if hasMissingFloat {
			visit(missingFloat)
		}
		return
	}
	switch t := raw.(type) {
	case []any:
		if len(t) == 0 {
			if hasMissingFloat {
				visit(missingFloat)
			}
			return
		}
		visited := false
		var walk func([]any)
		walk = func(arr []any) {
			for _, e := range arr {
				switch sub := e.(type) {
				case nil:
				case []any:
					walk(sub)
				default:
					visited = true
					if f, fok := numericFromRaw(idx, field, sub); fok {
						visit(f)
					}
				}
			}
		}
		walk(t)
		if !visited && hasMissingFloat {
			visit(missingFloat)
		}
	default:
		if f, fok := numericFromRaw(idx, field, raw); fok {
			visit(f)
		}
	}
}

func countRawFieldValues(v any) int {
	switch t := v.(type) {
	case nil:
		return 0
	case []any:
		n := 0
		for _, e := range t {
			n += countRawFieldValues(e)
		}
		return n
	default:
		return 1
	}
}

func evalDirectMetricAgg(def map[string]any, hits []Hit, idx *model.Index) (any, *apierr.Error) {
	kind := aggTypeOf(def)
	spec := def[kind].(map[string]any)
	field, _ := jsonv.ToString(spec["field"])

	switch kind {
	case "cardinality":
		return cardinalityAggDirect(spec, hits, idx)

	case "percentiles":
		return percentilesAggStream(spec, idx, "", func(visit func(float64)) *apierr.Error {
			visitDirectNumericValues(hits, idx, field, spec, visit)
			return nil
		})

	case "percentile_ranks":
		return percentileRanksAggStream(spec, idx, "", func(visit func(float64)) *apierr.Error {
			visitDirectNumericValues(hits, idx, field, spec, visit)
			return nil
		})

	case "value_count":
		if err := validateMetricParams("value_count", spec, commonMetricParams); err != nil {
			return nil, err
		}
		_, hasMissing := metricMissingValue(spec)
		defField, _ := mapping.FieldDef(idx, field)
		fieldType, _ := defField["type"].(string)
		count := 0
		if numCol := numericSortColumnFor(idx, field, fieldType, hits); numCol != nil {
			for _, hit := range hits {
				if _, present, ok := numCol.RawBits(hit.Ordinal - 1); ok {
					if present || hasMissing {
						count++
					}
					continue
				}
				raw, _ := rootAggValue(hit.Doc, idx.DocValues[hit.ID], field)
				n := countRawFieldValues(raw)
				if n == 0 && hasMissing {
					n = 1
				}
				count += n
			}
			return map[string]any{"value": count}, nil
		}
		for _, hit := range hits {
			raw, _ := rootAggValue(hit.Doc, idx.DocValues[hit.ID], field)
			n := countRawFieldValues(raw)
			if n == 0 && hasMissing {
				n = 1
			}
			count += n
		}
		return map[string]any{"value": count}, nil

	case "sum":
		if err := validateMetricParams("sum", spec, commonMetricParams); err != nil {
			return nil, err
		}
		if err := metricUnsupported(idx, field, "sum", ""); err != nil {
			return nil, err
		}
		var sum compensatedSum
		visitDirectNumericValues(hits, idx, field, spec, func(v float64) {
			sum.add(v)
		})
		return metricValueObject(sum.value, true, spec, idx, field), nil

	case "min":
		if err := validateMetricParams("min", spec, commonMetricParams); err != nil {
			return nil, err
		}
		if err := metricUnsupported(idx, field, "min", ""); err != nil {
			return nil, err
		}
		minV := 0.0
		has := false
		visitDirectNumericValues(hits, idx, field, spec, func(v float64) {
			if !has || v < minV {
				minV = v
				has = true
			}
		})
		return metricValueObject(minV, has, spec, idx, field), nil

	case "max":
		if err := validateMetricParams("max", spec, commonMetricParams); err != nil {
			return nil, err
		}
		if err := metricUnsupported(idx, field, "max", ""); err != nil {
			return nil, err
		}
		maxV := 0.0
		has := false
		visitDirectNumericValues(hits, idx, field, spec, func(v float64) {
			if !has || v > maxV {
				maxV = v
				has = true
			}
		})
		return metricValueObject(maxV, has, spec, idx, field), nil

	case "avg":
		if err := validateMetricParams("avg", spec, commonMetricParams); err != nil {
			return nil, err
		}
		if err := metricUnsupported(idx, field, "avg", ""); err != nil {
			return nil, err
		}
		var sum compensatedSum
		n := 0
		visitDirectNumericValues(hits, idx, field, spec, func(v float64) {
			sum.add(v)
			n++
		})
		if n == 0 {
			return metricValueObject(0, false, spec, idx, field), nil
		}
		return metricValueObject(sum.value/float64(n), true, spec, idx, field), nil

	case "stats":
		if err := validateMetricParams("stats", spec, commonMetricParams); err != nil {
			return nil, err
		}
		if err := metricUnsupported(idx, field, "stats", ""); err != nil {
			return nil, err
		}
		var sum compensatedSum
		n := 0
		minV, maxV := 0.0, 0.0
		visitDirectNumericValues(hits, idx, field, spec, func(v float64) {
			if n == 0 || v < minV {
				minV = v
			}
			if n == 0 || v > maxV {
				maxV = v
			}
			sum.add(v)
			n++
		})
		if n == 0 {
			return ojson.Object{{"count", 0}, {"min", nil}, {"max", nil}, {"avg", nil}, {"sum", jsonv.Float(0)}}, nil
		}
		avg := sum.value / float64(n)
		out := ojson.Object{
			{"count", n}, {"min", jsonv.Float(minV)}, {"max", jsonv.Float(maxV)},
			{"avg", jsonv.Float(avg)}, {"sum", jsonv.Float(sum.value)},
		}
		format, _ := jsonv.ToString(spec["format"])
		fdef, _ := mapping.FieldDef(idx, field)
		ft, _ := fdef["type"].(string)
		if ft == "date" || ft == "date_nanos" {
			fmtFor := format
			if fmtFor == "" {
				fmtFor = "strict_date_optional_time"
			}
			out = append(out,
				ojson.KV{"min_as_string", search.FormatDocValue(idx, field, ft, int64(minV), fmtFor)},
				ojson.KV{"max_as_string", search.FormatDocValue(idx, field, ft, int64(maxV), fmtFor)},
				ojson.KV{"avg_as_string", search.FormatDocValue(idx, field, ft, int64(avg), fmtFor)},
				ojson.KV{"sum_as_string", search.FormatDocValue(idx, field, ft, int64(sum.value), fmtFor)})
		} else if format != "" {
			out = append(out,
				ojson.KV{"min_as_string", fmtMetricNumber(minV, format)},
				ojson.KV{"max_as_string", fmtMetricNumber(maxV, format)},
				ojson.KV{"avg_as_string", fmtMetricNumber(avg, format)},
				ojson.KV{"sum_as_string", fmtMetricNumber(sum.value, format)})
		}
		return out, nil

	case "extended_stats":
		allowed := map[string]bool{"field": true, "missing": true, "script": true, "format": true, "sigma": true}
		if err := validateMetricParams("extended_stats", spec, allowed); err != nil {
			return nil, err
		}
		if v, ok := jsonv.ToFloat(spec["sigma"]); ok && v < 0 {
			return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
				Reason: "Failed to parse aggregation [a]",
				CausedBy: &apierr.Error{Type: "illegal_argument_exception",
					Reason: fmt.Sprintf("[sigma] must be greater than or equal to 0. Found [%s] in [a]", formatFloatOne(v))}}
		}
		if err := metricUnsupported(idx, field, "extended_stats", ""); err != nil {
			return nil, err
		}
		var sum, sq compensatedSum
		n := 0
		minV, maxV := 0.0, 0.0
		visitDirectNumericValues(hits, idx, field, spec, func(v float64) {
			if n == 0 || v < minV {
				minV = v
			}
			if n == 0 || v > maxV {
				maxV = v
			}
			sum.add(v)
			sq.add(v * v)
			n++
		})
		if n == 0 {
			return ojson.Object{
				{"count", 0}, {"min", nil}, {"max", nil}, {"avg", nil}, {"sum", jsonv.Float(0)},
				{"sum_of_squares", nil}, {"variance", nil}, {"variance_population", nil},
				{"variance_sampling", nil}, {"std_deviation", nil}, {"std_deviation_population", nil},
				{"std_deviation_sampling", nil},
				{"std_deviation_bounds", ojson.Object{{"upper", nil}, {"lower", nil}, {"upper_population", nil},
					{"lower_population", nil}, {"upper_sampling", nil}, {"lower_sampling", nil}}},
			}, nil
		}
		avg := sum.value / float64(n)
		sumSq := sq.value
		varPop := sumSq/float64(n) - avg*avg
		if varPop < 0 {
			varPop = 0
		}
		var varSample any = nil
		var stdSample any = nil
		if n > 1 {
			vs := (sumSq - float64(n)*avg*avg) / float64(n-1)
			varSample = jsonv.Float(vs)
			stdSample = jsonv.Float(math.Sqrt(vs))
		}
		stdPop := math.Sqrt(varPop)
		sigma := 2.0
		if v, ok := jsonv.ToFloat(spec["sigma"]); ok {
			sigma = v
		}
		return ojson.Object{
			{"count", n}, {"min", jsonv.Float(minV)}, {"max", jsonv.Float(maxV)},
			{"avg", jsonv.Float(avg)}, {"sum", jsonv.Float(sum.value)}, {"sum_of_squares", jsonv.Float(sumSq)},
			{"variance", jsonv.Float(varPop)}, {"variance_population", jsonv.Float(varPop)},
			{"variance_sampling", varSample}, {"std_deviation", jsonv.Float(stdPop)},
			{"std_deviation_population", jsonv.Float(stdPop)}, {"std_deviation_sampling", stdSample},
			{"std_deviation_bounds", ojson.Object{
				{"upper", jsonv.Float(avg + sigma*stdPop)}, {"lower", jsonv.Float(avg - sigma*stdPop)},
				{"upper_population", jsonv.Float(avg + sigma*stdPop)}, {"lower_population", jsonv.Float(avg - sigma*stdPop)},
				{"upper_sampling", anyOrNil(stdSample, func(s float64) float64 { return avg + sigma*s })},
				{"lower_sampling", anyOrNil(stdSample, func(s float64) float64 { return avg - sigma*s })},
			}},
		}, nil
	}
	return nil, nil
}
