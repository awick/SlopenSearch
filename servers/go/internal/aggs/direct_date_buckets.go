package aggs

import (
	"fmt"
	"sort"
	"time"

	"slopensearch/internal/apierr"
	"slopensearch/internal/dates"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/ojson"
)

func visitDirectDateMillis(hits []Hit, allDocs bool, idx *model.Index, field, ft string, hasMissing bool, missingMs int64, visit func(int64)) {
	if ft == "date" && ((allDocs && len(idx.Order) > 0) || (!allDocs && len(hits) > 0 && hits[0].Ordinal > 0)) {
		if numCol := idx.SortNumericColumn(field, false); numCol != nil {
			if allDocs {
				order := idx.Order
				for pos := range order {
					if bits, present, ok := numCol.RawBits(pos); ok {
						if present {
							visit(int64(bits))
						} else if hasMissing {
							visit(missingMs)
						}
						continue
					}
					id := order[pos]
					raw, ok := rootAggValue(idx.Docs[id], idx.DocValues[id], field)
					if !ok {
						if hasMissing {
							visit(missingMs)
						}
						continue
					}
					if arr, isArr := raw.([]any); isArr && len(arr) == 1 {
						raw = arr[0]
					}
					if ms, mok := mapping.DateMillis(idx, field, ft, raw); mok {
						visit(ms)
					}
				}
				return
			}
			for _, hit := range hits {
				if bits, present, ok := numCol.RawBits(hit.Ordinal - 1); ok {
					if present {
						visit(int64(bits))
					} else if hasMissing {
						visit(missingMs)
					}
					continue
				}
				raw, ok := rootAggValue(hit.Doc, idx.DocValues[hit.ID], field)
				if !ok {
					if hasMissing {
						visit(missingMs)
					}
					continue
				}
				if arr, isArr := raw.([]any); isArr && len(arr) == 1 {
					raw = arr[0]
				}
				if ms, mok := mapping.DateMillis(idx, field, ft, raw); mok {
					visit(ms)
				}
			}
			return
		}
	}
	if allDocs {
		for _, id := range idx.Order {
			raw, ok := rootAggValue(idx.Docs[id], idx.DocValues[id], field)
			if !ok {
				if hasMissing {
					visit(missingMs)
				}
				continue
			}
			if arr, isArr := raw.([]any); isArr && len(arr) == 1 {
				raw = arr[0]
			}
			if ms, mok := mapping.DateMillis(idx, field, ft, raw); mok {
				visit(ms)
			}
		}
		return
	}
	for _, hit := range hits {
		raw, ok := rootAggValue(hit.Doc, idx.DocValues[hit.ID], field)
		if !ok {
			if hasMissing {
				visit(missingMs)
			}
			continue
		}
		if arr, isArr := raw.([]any); isArr && len(arr) == 1 {
			raw = arr[0]
		}
		if ms, mok := mapping.DateMillis(idx, field, ft, raw); mok {
			visit(ms)
		}
	}
}

func dateHistogramAggDirect(field string, spec map[string]any, hits []Hit, allDocs bool, idx *model.Index) (any, *apierr.Error) {
	ft := idx.FieldTypes[field]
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
	missing, hasMissing := spec["missing"]
	var missingMs int64
	if hasMissing {
		var ok bool
		missingMs, ok = parseDateHistBound(missing, ft, idx, field, format)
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
	visitDirectDateMillis(hits, allDocs, idx, field, ft, hasMissing, missingMs, func(ms int64) {
		counts[startFor(ms)]++
	})
	keys := make([]int64, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	parseBound := func(raw any) (int64, bool) {
		return parseDateHistBound(raw, ft, idx, field, format)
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
	bmaps := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		bmaps = append(bmaps, map[string]any{
			"key":           k,
			"doc_count":     counts[k],
			"key_as_string": formatDateHistKey(k, format, loc, tz != ""),
		})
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
	buckets := make([]any, len(bmaps))
	for i, b := range bmaps {
		buckets[i] = b
	}
	return map[string]any{"buckets": buckets}, nil
}

func dateRangeAggDirect(name, field string, spec map[string]any, hits []Hit, allDocs bool, idx *model.Index) (any, *apierr.Error) {
	rawRanges, hasRanges := spec["ranges"]
	ranges, ok := rawRanges.([]any)
	if !hasRanges || !ok || len(ranges) == 0 {
		return nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "No [ranges] specified for the [" + name + "] aggregation"}
	}
	def, _ := mapping.FieldDef(idx, field)
	ft, _ := def["type"].(string)
	if ft == "" {
		ft = "date"
	}
	format, _ := jsonv.ToString(spec["format"])
	tz, _ := jsonv.ToString(spec["time_zone"])
	if _, terr := aggZone(spec, "date_range"); terr != nil {
		return nil, terr
	}
	keyed, _ := spec["keyed"].(bool)
	missing, hasMissing := spec["missing"]
	var missingMs int64
	hasMissingMs := false
	if hasMissing {
		missingMs, hasMissingMs = mapping.DateMillis(idx, field, ft, missing)
	}
	now := time.Now().UTC()
	type rng struct {
		from, to int64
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
		if v, ok := r["from"]; ok {
			if ms, ok := parseRangeDateValue(v, def, format, tz, now); ok {
				x.from, x.hasFrom = ms, true
			}
		}
		if v, ok := r["to"]; ok {
			if ms, ok := parseRangeDateValue(v, def, format, tz, now); ok {
				x.to, x.hasTo = ms, true
			}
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
		return false
	})
	visitDirectDateMillis(hits, allDocs, idx, field, ft, hasMissingMs, missingMs, func(ms int64) {
		for i := range parsed {
			x := &parsed[i]
			if x.hasFrom && ms < x.from {
				continue
			}
			if x.hasTo && ms >= x.to {
				continue
			}
			x.count++
		}
	})
	loc, _ := dates.ParseLocation(tz)
	if loc == nil {
		loc = time.UTC
	}
	fmtDate := func(ms int64) string {
		t := time.UnixMilli(ms).In(loc)
		if format != "" {
			if layout := dates.JavaFormatToGo(format); layout != "" {
				return t.Format(layout)
			}
		}
		return t.Format("2006-01-02T15:04:05.000Z07:00")
	}
	buckets := make([]any, 0, len(parsed))
	keyedBuckets := ojson.Object{}
	for i := range parsed {
		x := &parsed[i]
		b := map[string]any{"doc_count": x.count}
		fromS, toS := "*", "*"
		if x.hasFrom {
			fromS = fmtDate(x.from)
			b["from"] = jsonv.Float(float64(x.from))
			b["from_as_string"] = fromS
		}
		if x.hasTo {
			toS = fmtDate(x.to)
			b["to"] = jsonv.Float(float64(x.to))
			b["to_as_string"] = toS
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
