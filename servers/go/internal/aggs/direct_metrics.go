package aggs

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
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
		"percentiles", "percentile_ranks", "histogram", "range", "date_histogram", "date_range":
		return true
	}
	return false
}

// canDirectMetrics reports whether every aggregation in aggs can be evaluated
// directly over hits + cached columns / idx.DocValues without allocating an
// aggDocs map per hit.
func canDirectMetricsSpec(aggs map[string]any, idx *model.Index) bool {
	if len(aggs) == 0 || idx == nil {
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
		if kind == "histogram" || kind == "range" {
			ft := idx.FieldTypes[field]
			if !mapping.IsNumericType(ft) && !mapping.IsIntegerKind(ft) {
				return false
			}
			if ft == "date" || ft == "date_nanos" {
				return false
			}
		}
		if kind == "date_histogram" || kind == "date_range" {
			ft := idx.FieldTypes[field]
			if ft != "date" && ft != "date_nanos" {
				return false
			}
		}
	}
	return true
}

func canDirectMetrics(aggs map[string]any, hits []Hit, idx *model.Index, pathPrefix string) bool {
	if pathPrefix != "" || !canDirectMetricsSpec(aggs, idx) {
		return false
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

func numericSortColumnFor(idx *model.Index, field, fieldType string, hits []Hit, allDocs bool) *model.NumericSortColumn {
	if allDocs {
		if len(idx.Order) == 0 {
			return nil
		}
	} else if len(hits) == 0 || hits[0].Ordinal <= 0 {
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

func visitDirectNumericValues(hits []Hit, allDocs bool, idx *model.Index, field string, spec map[string]any, visit func(float64)) {
	def, _ := mapping.FieldDef(idx, field)
	fieldType, _ := def["type"].(string)
	missing, hasMissing := metricMissingValue(spec)
	var missingFloat float64
	hasMissingFloat := false
	if hasMissing {
		missingFloat, hasMissingFloat = numericFromRaw(idx, field, missing)
	}

	if numCol := numericSortColumnFor(idx, field, fieldType, hits, allDocs); numCol != nil {
		if allDocs {
			order := idx.Order
			for pos := range order {
				if f, present, ok := numCol.FloatValue(pos); ok {
					if present {
						visit(f)
					} else if hasMissingFloat {
						visit(missingFloat)
					}
					continue
				}
				id := order[pos]
				visitRawNumeric(idx, field, Hit{Idx: idx, ID: id, Doc: idx.Docs[id]}, hasMissingFloat, missingFloat, visit)
			}
			return
		}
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

	if allDocs {
		for _, id := range idx.Order {
			visitRawNumeric(idx, field, Hit{Idx: idx, ID: id, Doc: idx.Docs[id]}, hasMissingFloat, missingFloat, visit)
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

func evalDirectMetricAgg(name string, def map[string]any, hits []Hit, idx *model.Index, allDocs bool) (any, *apierr.Error) {
	kind := aggTypeOf(def)
	spec := def[kind].(map[string]any)
	field, _ := jsonv.ToString(spec["field"])

	switch kind {
	case "histogram":
		return histogramAggDirect(name, field, spec, hits, allDocs, idx)

	case "range":
		return rangeAggDirect(name, field, spec, hits, allDocs, idx)

	case "date_histogram":
		return dateHistogramAggDirect(field, spec, hits, allDocs, idx)

	case "date_range":
		return dateRangeAggDirect(name, field, spec, hits, allDocs, idx)

	case "cardinality":
		return cardinalityAggDirect(spec, hits, allDocs, idx)

	case "percentiles":
		return percentilesAggStream(spec, idx, "", func(visit func(float64)) *apierr.Error {
			visitDirectNumericValues(hits, allDocs, idx, field, spec, visit)
			return nil
		})

	case "percentile_ranks":
		return percentileRanksAggStream(spec, idx, "", func(visit func(float64)) *apierr.Error {
			visitDirectNumericValues(hits, allDocs, idx, field, spec, visit)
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
		if numCol := numericSortColumnFor(idx, field, fieldType, hits, allDocs); numCol != nil {
			if allDocs {
				order := idx.Order
				for pos := range order {
					if _, present, ok := numCol.RawBits(pos); ok {
						if present || hasMissing {
							count++
						}
						continue
					}
					id := order[pos]
					raw, _ := rootAggValue(idx.Docs[id], idx.DocValues[id], field)
					n := countRawFieldValues(raw)
					if n == 0 && hasMissing {
						n = 1
					}
					count += n
				}
				return map[string]any{"value": count}, nil
			}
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
		if allDocs {
			for _, id := range idx.Order {
				raw, _ := rootAggValue(idx.Docs[id], idx.DocValues[id], field)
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
		visitDirectNumericValues(hits, allDocs, idx, field, spec, func(v float64) {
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
		visitDirectNumericValues(hits, allDocs, idx, field, spec, func(v float64) {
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
		visitDirectNumericValues(hits, allDocs, idx, field, spec, func(v float64) {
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
		visitDirectNumericValues(hits, allDocs, idx, field, spec, func(v float64) {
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
		visitDirectNumericValues(hits, allDocs, idx, field, spec, func(v float64) {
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
		visitDirectNumericValues(hits, allDocs, idx, field, spec, func(v float64) {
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

// visitDirectDocNumericValues calls visit once per document with its numeric
// values (the missing value when it has none), so multi-valued documents can be
// counted once per bucket or range. vals is reused between calls.
func visitDirectDocNumericValues(hits []Hit, allDocs bool, idx *model.Index, field string, spec map[string]any, visit func(vals []float64)) {
	def, _ := mapping.FieldDef(idx, field)
	fieldType, _ := def["type"].(string)
	missing, hasMissing := metricMissingValue(spec)
	var missingFloat float64
	hasMissingFloat := false
	if hasMissing {
		missingFloat, hasMissingFloat = jsonv.ToFloat(missing)
	}
	buf := make([]float64, 0, 4)
	one := func(f float64) {
		buf = append(buf[:0], f)
		visit(buf)
	}
	visitRaw := func(doc map[string]any, id string) {
		raw, ok := rootAggValue(doc, idx.DocValues[id], field)
		if !ok {
			if hasMissingFloat {
				one(missingFloat)
			}
			return
		}
		buf = buf[:0]
		if arr, isArr := raw.([]any); isArr {
			for _, e := range arr {
				if f, fok := jsonv.ToFloat(e); fok {
					buf = append(buf, f)
				}
			}
		} else if f, fok := jsonv.ToFloat(raw); fok {
			buf = append(buf, f)
		}
		if len(buf) > 0 {
			visit(buf)
		}
	}
	if numCol := numericSortColumnFor(idx, field, fieldType, hits, allDocs); numCol != nil {
		if allDocs {
			for pos, id := range idx.Order {
				if f, present, ok := numCol.FloatValue(pos); ok {
					if present {
						one(f)
					} else if hasMissingFloat {
						one(missingFloat)
					}
					continue
				}
				visitRaw(idx.Docs[id], id)
			}
			return
		}
		for _, hit := range hits {
			if f, present, ok := numCol.FloatValue(hit.Ordinal - 1); ok {
				if present {
					one(f)
				} else if hasMissingFloat {
					one(missingFloat)
				}
				continue
			}
			visitRaw(hit.Doc, hit.ID)
		}
		return
	}
	if allDocs {
		for _, id := range idx.Order {
			visitRaw(idx.Docs[id], id)
		}
		return
	}
	for _, hit := range hits {
		visitRaw(hit.Doc, hit.ID)
	}
}

func histogramAggDirect(name, field string, spec map[string]any, hits []Hit, allDocs bool, idx *model.Index) (any, *apierr.Error) {
	ft := idx.FieldTypes[field]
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
	keyed, _ := spec["keyed"].(bool)
	minDocCount := jsonv.Int(spec, "min_doc_count", 0)
	counts := map[float64]int{}
	keysOf := make([]float64, 0, 4)
	visitDirectDocNumericValues(hits, allDocs, idx, field, spec, func(vals []float64) {
		// a document counts once in each bucket its values touch
		keysOf = keysOf[:0]
		for _, f := range vals {
			key := math.Floor((f-offset)/interval)*interval + offset
			if !slices.Contains(keysOf, key) {
				keysOf = append(keysOf, key)
				counts[key]++
			}
		}
	})
	keys := make([]float64, 0, len(counts))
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
	bmaps := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		bmaps = append(bmaps, map[string]any{"key": jsonv.Float(k), "doc_count": counts[k]})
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
	buckets := make([]any, len(bmaps))
	for i, b := range bmaps {
		buckets[i] = b
	}
	return map[string]any{"buckets": buckets}, nil
}

func rangeAggDirect(name, field string, spec map[string]any, hits []Hit, allDocs bool, idx *model.Index) (any, *apierr.Error) {
	rawRanges, hasRanges := spec["ranges"]
	ranges, ok := rawRanges.([]any)
	if !hasRanges || !ok || len(ranges) == 0 {
		return nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "No [ranges] specified for the [" + name + "] aggregation"}
	}
	format, _ := jsonv.ToString(spec["format"])
	keyed, _ := spec["keyed"].(bool)
	type rng struct {
		from, to float64
		hasFrom  bool
		hasTo    bool
		key      string
		custom   bool
		count    int
	}
	parsed := make([]rng, 0, len(ranges))
	for _, rr := range ranges {
		r, ok := rr.(map[string]any)
		if !ok {
			continue
		}
		var x rng
		if v, ok := jsonv.ToFloat(r["from"]); ok {
			x.from, x.hasFrom = v, true
		}
		if v, ok := jsonv.ToFloat(r["to"]); ok {
			x.to, x.hasTo = v, true
		}
		if k, ok := jsonv.ToString(r["key"]); ok {
			x.key, x.custom = k, true
		}
		parsed = append(parsed, x)
	}
	sort.SliceStable(parsed, func(i, j int) bool {
		a, b := parsed[i], parsed[j]
		if a.hasFrom != b.hasFrom {
			return !a.hasFrom
		}
		if a.hasFrom && a.from != b.from {
			return a.from < b.from
		}
		if a.hasTo != b.hasTo {
			return a.hasTo
		}
		if a.hasTo && a.to != b.to {
			return a.to < b.to
		}
		return false
	})
	visitDirectDocNumericValues(hits, allDocs, idx, field, spec, func(vals []float64) {
		// a document counts once in each range any of its values falls in
		for i := range parsed {
			r := &parsed[i]
			for _, n := range vals {
				if r.hasFrom && !(n >= r.from) {
					continue
				}
				if r.hasTo && !(n < r.to) {
					continue
				}
				r.count++
				break
			}
		}
	})
	buckets := make([]any, 0, len(parsed))
	keyedBuckets := ojson.Object{}
	for i := range parsed {
		x := &parsed[i]
		b := map[string]any{"doc_count": x.count}
		fromS, toS := "*", "*"
		if x.hasFrom {
			b["from"] = jsonv.Float(x.from)
			fromS = rangeKeyNumber(x.from)
			if format != "" {
				b["from_as_string"] = fmtMetricNumber(x.from, format)
			}
		}
		if x.hasTo {
			b["to"] = jsonv.Float(x.to)
			toS = rangeKeyNumber(x.to)
			if format != "" {
				b["to_as_string"] = fmtMetricNumber(x.to, format)
			}
		}
		key := fromS + "-" + toS
		if x.custom {
			key = x.key
		}
		if !keyed {
			b["key"] = key
		}
		if keyed {
			keyedBuckets = append(keyedBuckets, ojson.KV{key, b})
		} else {
			buckets = append(buckets, b)
		}
	}
	if keyed {
		return map[string]any{"buckets": keyedBuckets}, nil
	}
	return map[string]any{"buckets": buckets}, nil
}

// CanEvaluateOrdinalMetrics reports whether every aggregation in aggs is a
// single-field numeric metric (sum, min, max, avg, value_count) backed by a
// single-valued NumericSortColumn so it can be computed in one streaming pass
// over matching document ordinals without materializing []Hit.
func CanEvaluateOrdinalMetrics(aggs map[string]any, idx *model.Index) bool {
	if len(aggs) == 0 || idx == nil {
		return false
	}
	if derived, _ := idx.Mappings["derived"].(map[string]any); len(derived) != 0 {
		return false
	}
	for name, raw := range aggs {
		if strings.ContainsAny(name, "[]>") {
			return false
		}
		def, ok := raw.(map[string]any)
		if !ok || len(def) == 0 || len(subAggsOf(def)) > 0 || len(aggDefinitionTypes(def)) > 1 {
			return false
		}
		kind := aggTypeOf(def)
		switch kind {
		case "sum", "min", "max", "avg", "value_count":
		default:
			return false
		}
		spec, ok := def[kind].(map[string]any)
		if !ok {
			return false
		}
		if _, scripted := spec["script"]; scripted {
			return false
		}
		if _, hasMissing := metricMissingValue(spec); hasMissing {
			return false
		}
		field, _ := jsonv.ToString(spec["field"])
		if field == "" || strings.Contains(field, ".") || strings.HasPrefix(field, "_") {
			return false
		}
		ft := idx.FieldTypes[field]
		var floating bool
		switch ft {
		case "date", "date_nanos", "byte", "short", "integer", "long":
			floating = false
		case "double", "float", "half_float", "scaled_float":
			floating = true
		default:
			return false
		}
		col := idx.SortNumericColumn(field, floating)
		if !col.AllSingle() {
			return false
		}
	}
	return true
}

// EvaluateOrdinalMetrics evaluates all numeric metrics in aggs in a single
// pass over matching document ordinals yielded by forEach. Returns the
// aggregations map, total matched documents, and any validation error.
func EvaluateOrdinalMetrics(
	aggs map[string]any,
	idx *model.Index,
	typed bool,
	forEach func(fn func(ord int32)),
) (map[string]any, int, *apierr.Error) {
	type planItem struct {
		name  string
		kind  string
		field string
		spec  map[string]any
		col   *model.NumericSortColumn
		sum   compensatedSum
		minV  float64
		maxV  float64
		count int
		has   bool
	}
	items := make([]planItem, 0, len(aggs))
	for name, raw := range aggs {
		def := raw.(map[string]any)
		kind := aggTypeOf(def)
		spec := def[kind].(map[string]any)
		if err := validateMetricParams(kind, spec, commonMetricParams); err != nil {
			return nil, 0, err
		}
		field, _ := jsonv.ToString(spec["field"])
		if kind != "value_count" {
			if err := metricUnsupported(idx, field, kind, ""); err != nil {
				return nil, 0, err
			}
		}
		ft := idx.FieldTypes[field]
		floating := ft == "double" || ft == "float" || ft == "half_float" || ft == "scaled_float"
		col := idx.SortNumericColumn(field, floating)
		items = append(items, planItem{
			name:  name,
			kind:  kind,
			field: field,
			spec:  spec,
			col:   col,
		})
	}

	total := 0
	forEach(func(ord int32) {
		total++
		o := int(ord)
		for i := range items {
			it := &items[i]
			f, present, ok := it.col.FloatValue(o)
			if !ok || !present {
				continue
			}
			switch it.kind {
			case "sum":
				it.sum.add(f)
			case "avg":
				it.sum.add(f)
				it.count++
			case "min":
				if !it.has || f < it.minV {
					it.minV = f
					it.has = true
				}
			case "max":
				if !it.has || f > it.maxV {
					it.maxV = f
					it.has = true
				}
			case "value_count":
				it.count++
			}
		}
	})

	out := make(map[string]any, len(items))
	for i := range items {
		it := &items[i]
		key := it.name
		if typed {
			key = it.kind + "#" + it.name
		}
		switch it.kind {
		case "sum":
			out[key] = metricValueObject(it.sum.value, true, it.spec, idx, it.field)
		case "avg":
			if it.count == 0 {
				out[key] = metricValueObject(0, false, it.spec, idx, it.field)
			} else {
				out[key] = metricValueObject(it.sum.value/float64(it.count), true, it.spec, idx, it.field)
			}
		case "min":
			out[key] = metricValueObject(it.minV, it.has, it.spec, idx, it.field)
		case "max":
			out[key] = metricValueObject(it.maxV, it.has, it.spec, idx, it.field)
		case "value_count":
			out[key] = map[string]any{"value": it.count}
		}
	}
	return out, total, nil
}
