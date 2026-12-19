package aggs

import (
	"encoding/json"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"slopensearch/internal/analysis"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/ojson"
)

// termsMetricsPlan reads just the bucket field and the numeric metric fields
// directly from matched hits.
type termsMetricsPlan struct {
	hits          []Hit
	allDocs       bool
	termRoot      string
	termChild     string
	termRootText  bool
	termFielddata bool
	termAnalyzer  string
	metrics       []projectedMetric
	metricFields  []string
}

type projectedMetric struct {
	kind, name, field string
	spec              map[string]any
	valueSlot         int
	missing           float64
	hasMissing        bool
}

func prepareTermsMetrics(aggs map[string]any, hits []Hit, idx *model.Index, pathPrefix string, typed bool) *termsMetricsPlan {
	if len(aggs) != 1 || pathPrefix != "" || idx == nil {
		return nil
	}
	if derived, _ := idx.Mappings["derived"].(map[string]any); len(derived) != 0 {
		return nil
	}
	var def map[string]any
	for _, raw := range aggs {
		def, _ = raw.(map[string]any)
	}
	if aggTypeOf(def) != "terms" {
		return nil
	}
	terms, _ := def["terms"].(map[string]any)
	field, _ := terms["field"].(string)
	root, child, multifield := strings.Cut(field, ".")
	if _, scripted := terms["script"]; scripted || root == "" || idx.FieldTypes[field] != "keyword" || strings.HasPrefix(root, "_") {
		return nil
	}
	rootDef, _ := mapping.FieldDef(idx, root)
	rootType, _ := rootDef["type"].(string)
	if multifield {
		fields, _ := rootDef["fields"].(map[string]any)
		childDef, _ := fields[child].(map[string]any)
		if childDef["type"] != "keyword" || strings.Contains(child, ".") || (rootType != "text" && rootType != "keyword") {
			return nil
		}
	} else if rootType != "keyword" {
		return nil
	}
	sub := subAggsOf(def)
	var metrics []projectedMetric
	var metricFields []string
	fieldSlots := make(map[string]int, len(sub))
	if len(sub) > 0 {
		metrics = make([]projectedMetric, 0, len(sub))
	}
	for _, name := range jsonv.SortedKeys(sub) {
		metric, _ := sub[name].(map[string]any)
		if len(metric) != 1 || strings.ContainsAny(name, "[]>") {
			return nil
		}
		kind := aggTypeOf(metric)
		switch kind {
		case "sum", "min", "max", "avg":
		default:
			return nil
		}
		spec, _ := metric[kind].(map[string]any)
		field, _ := spec["field"].(string)
		if _, scripted := spec["script"]; scripted || field == "" || strings.Contains(field, ".") || strings.HasPrefix(field, "_") {
			return nil
		}
		fieldDef, _ := mapping.FieldDef(idx, field)
		fieldType, _ := fieldDef["type"].(string)
		if fieldType == "date" || fieldType == "date_nanos" || (!mapping.IsNumericType(fieldType) && !mapping.IsIntegerKind(fieldType)) ||
			validateMetricParams(kind, spec, commonMetricParams) != nil || metricUnsupported(idx, field, kind, "") != nil {
			return nil
		}
		if typed {
			name = kind + "#" + name
		}
		missing, hasMissing := jsonv.ToFloat(spec["missing"])
		slot, exists := fieldSlots[field]
		if !exists {
			slot = len(metricFields)
			fieldSlots[field] = slot
			metricFields = append(metricFields, field)
		}
		metrics = append(metrics, projectedMetric{
			kind: kind, name: name, field: field, spec: spec, valueSlot: slot,
			missing: missing, hasMissing: hasMissing,
		})
	}
	for _, hit := range hits {
		if _, nested := hit.Doc["__slop_nested_ctx"]; nested {
			return nil
		}
		if _, prepared := hit.Doc["__slop_id"]; prepared || hit.Idx != idx || hit.ID == "" {
			return nil
		}
	}
	fielddata, _ := rootDef["fielddata"].(bool)
	analyzer, _ := rootDef["analyzer"].(string)
	return &termsMetricsPlan{
		hits: hits, termRoot: root, termChild: child, termRootText: rootType == "text",
		termFielddata: fielddata, termAnalyzer: analyzer, metrics: metrics, metricFields: metricFields,
	}
}

func rootAggValue(source map[string]any, indexed model.DocFieldValues, field string) (any, bool) {
	if !indexed.IsNil() {
		var buf [1]any
		if vals, ok := indexed.GetInto(field, &buf); ok {
			switch len(vals) {
			case 0:
				return nil, false
			case 1:
				return vals[0], true
			default:
				return vals, true
			}
		}
	}
	v, ok := source[field]
	return v, ok
}

func appendFielddataTerms(out []any, idx *analysis.Index, analyzer, value string) []any {
	for _, tok := range analysis.Tokens(idx, analyzer, value) {
		out = append(out, tok.Term)
	}
	return out
}

func (p *termsMetricsPlan) termValue(doc map[string]any, dv model.DocFieldValues, idx *analysis.Index, cache map[string][]any) (any, bool) {
	var raw any
	var present bool
	var buf [1]any
	if !p.termRootText {
		raw, present = rootAggValue(doc, dv, p.termRoot)
	} else if vals, indexed := dv.GetInto(p.termRoot, &buf); indexed && p.termFielddata {
		var tokens []any
		if len(vals) == 1 {
			value, _ := jsonv.ScalarString(vals[0])
			var cached bool
			tokens, cached = cache[value]
			if !cached {
				tokens = appendFielddataTerms(nil, idx, p.termAnalyzer, value)
				if len(cache) < 1024 {
					cache[value] = tokens
				}
			}
		} else {
			for _, val := range vals {
				value, _ := jsonv.ScalarString(val)
				tokens = appendFielddataTerms(tokens, idx, p.termAnalyzer, value)
			}
		}
		return tokens, len(tokens) != 0
	} else if doc != nil {
		raw, present = doc[p.termRoot]
	} else {
		if p.termChild != "" {
			if v, ok := rootAggValue(nil, dv, p.termRoot+"."+p.termChild); ok {
				return v, true
			}
		}
		raw, present = rootAggValue(nil, dv, p.termRoot)
	}
	// FieldValue first tries a nested path on the injected root value, then
	// falls back to that root. Multifields use the same rule here.
	if p.termChild != "" {
		if obj, ok := raw.(map[string]any); ok {
			if value, hasChild := obj[p.termChild]; hasChild {
				return value, true
			}
		}
	}
	return raw, present
}

func visitProjectedTerms(raw any, ignoreAbove int, limited bool, visit func(any)) bool {
	if raw == nil {
		// a null is no value
		return false
	}
	if list, ok := raw.([]any); ok {
		seen := false
		for _, v := range list {
			if visitProjectedTerms(v, ignoreAbove, limited, visit) {
				seen = true
			}
		}
		return seen
	}
	if limited {
		if s, ok := jsonv.ScalarString(raw); ok && len([]rune(s)) > ignoreAbove {
			return false
		}
	}
	visit(raw)
	return true
}

type projectedMetricValue struct {
	sum     compensatedSum
	extreme float64
	count   int
}

func (v *projectedMetricValue) add(kind string, n float64) {
	switch kind {
	case "min":
		if v.count == 0 || n < v.extreme {
			v.extreme = n
		}
	case "max":
		if v.count == 0 || n > v.extreme {
			v.extreme = n
		}
	default:
		v.sum.add(n)
	}
	v.count++
}

func (v projectedMetricValue) result(metric projectedMetric, idx *model.Index) ojson.Object {
	n := v.sum.value
	switch metric.kind {
	case "min", "max":
		n = v.extreme
	case "avg":
		if v.count > 0 {
			n /= float64(v.count)
		}
	}
	return metricValueObject(n, v.count > 0 || metric.kind == "sum", metric.spec, idx, metric.field)
}

func addProjectedValues(result *projectedMetricValue, kind string, raw any) bool {
	switch v := raw.(type) {
	case nil:
		return false
	case []any:
		seen := false
		for _, item := range v {
			if addProjectedValues(result, kind, item) {
				seen = true
			}
		}
		return seen
	default:
		if n, ok := jsonv.ToFloat(v); ok {
			result.add(kind, n)
		}
		return true
	}
}

func (p *termsMetricsPlan) ordinalTerms(idx *model.Index, ignoreAbove int, limited bool) *model.TermOrdinalColumn {
	if p.allDocs {
		if len(idx.Order) < 512 {
			return nil
		}
	} else if len(p.hits) < max(512, len(idx.Order)/4) || p.hits[0].Ordinal == 0 {
		return nil
	}
	settings, err := json.Marshal(idx.Settings)
	if err != nil {
		return nil
	}
	variant := strconv.FormatBool(limited) + "\x00" + strconv.Itoa(ignoreAbove) + "\x00" + string(settings)
	analysisIndex := mapping.AnalysisIndex(idx)
	values := make(map[string][]any)
	return idx.TermOrdinals(p.termRoot+"\x00"+p.termChild, variant, func(doc map[string]any, dv model.DocFieldValues) (string, bool, bool) {
		raw, present := p.termValue(doc, dv, analysisIndex, values)
		if !present {
			return "", false, true
		}
		var value string
		count, allStrings := 0, true
		visitProjectedTerms(raw, ignoreAbove, limited, func(item any) {
			if text, ok := item.(string); ok {
				value = text
			} else {
				allStrings = false
			}
			count++
		})
		return value, count > 0, allStrings && count <= 1
	})
}

func (p *termsMetricsPlan) collect(idx *model.Index, ignoreAbove int, limited bool, missingTerm any, hasMissingTerm, useOrdinals bool,
	add func(any, map[string]any, bool) *termBucket) {
	analysisIndex := mapping.AnalysisIndex(idx)
	cache := make(map[string][]any)
	rawMetrics := make([]any, len(p.metricFields))
	var column *model.TermOrdinalColumn
	var ordinalBuckets []*termBucket
	if useOrdinals {
		column = p.ordinalTerms(idx, ignoreAbove, limited)
		if column != nil {
			ordinalBuckets = make([]*termBucket, column.NumTerms())
		}
	}
	if column != nil && len(p.metrics) == 0 {
		counts := make([]int, column.NumTerms())
		var missingCount int
		if p.allDocs {
			order := idx.Order
			for pos := range order {
				if ord, ok := column.Ordinal(pos); ok {
					if ord == 0 {
						missingCount++
					} else {
						counts[ord]++
					}
					continue
				}
				id := order[pos]
				dv := idx.DocValues[id]
				rawTerm, present := p.termValue(idx.Docs[id], dv, analysisIndex, cache)
				if present && visitProjectedTerms(rawTerm, ignoreAbove, limited, func(v any) {
					add(v, nil, false)
				}) {
					continue
				}
				if hasMissingTerm {
					missingCount++
				}
			}
		} else {
			for _, hit := range p.hits {
				if ord, ok := column.Ordinal(hit.Ordinal - 1); ok {
					if ord == 0 {
						missingCount++
					} else {
						counts[ord]++
					}
					continue
				}
				dv := idx.DocValues[hit.ID]
				rawTerm, present := p.termValue(hit.Doc, dv, analysisIndex, cache)
				if present && visitProjectedTerms(rawTerm, ignoreAbove, limited, func(v any) {
					add(v, nil, false)
				}) {
					continue
				}
				if hasMissingTerm {
					missingCount++
				}
			}
		}
		for ord := uint32(1); int(ord) < len(counts); ord++ {
			c := counts[ord]
			if c == 0 {
				continue
			}
			if b := add(column.Term(ord), nil, false); b != nil {
				b.count += c - 1
			}
		}
		if missingCount > 0 && hasMissingTerm {
			if b := add(missingTerm, nil, true); b != nil {
				b.count += missingCount - 1
			}
		}
		return
	}
	var metricColumn *model.NumericSortColumn
	if column != nil && len(p.metrics) >= 1 && len(p.metricFields) == 1 {
		field := p.metricFields[0]
		metricColumn = idx.SortNumericColumn(field, !mapping.IsIntegerKind(idx.FieldTypes[field]))
	}
	// Parallel columnar fast-path for all-docs terms + numeric sub-metrics when
	// both the term ordinal column and the numeric metric column are dense/single.
	if p.allDocs && column != nil && metricColumn != nil && metricColumn.AllSingle() &&
		len(p.metrics) > 0 && len(p.metricFields) == 1 && !hasMissingTerm {
		canParallel := true
		for _, m := range p.metrics {
			if m.hasMissing {
				canParallel = false
				break
			}
		}
		numTerms := column.NumTerms()
		totalDocs := len(idx.Order)
		if canParallel && totalDocs >= 4096 && numTerms > 0 && numTerms <= 65536 {
			workers := runtime.GOMAXPROCS(0)
			if workers > 8 {
				workers = 8
			}
			if workers < 1 {
				workers = 1
			}
			nMetrics := len(p.metrics)
			type workerState struct {
				counts  []int
				metrics []projectedMetricValue
				failed  bool
			}
			states := make([]workerState, workers)
			chunk := (totalDocs + workers - 1) / workers
			var wg sync.WaitGroup
			for w := 0; w < workers; w++ {
				start := w * chunk
				if start >= totalDocs {
					break
				}
				end := start + chunk
				if end > totalDocs {
					end = totalDocs
				}
				wg.Add(1)
				go func(wi, s, e int) {
					defer wg.Done()
					cnt := make([]int, numTerms)
					met := make([]projectedMetricValue, numTerms*nMetrics)
					for pos := s; pos < e; pos++ {
						ord, ok := column.Ordinal(pos)
						if !ok {
							states[wi].failed = true
							return
						}
						if ord == 0 {
							continue
						}
						cnt[ord]++
						val, present, fok := metricColumn.FloatValue(pos)
						if !fok {
							states[wi].failed = true
							return
						}
						if present {
							base := int(ord) * nMetrics
							for mi, m := range p.metrics {
								met[base+mi].add(m.kind, val)
							}
						}
					}
					states[wi] = workerState{counts: cnt, metrics: met}
				}(w, start, end)
			}
			wg.Wait()
			allOK := true
			for i := range states {
				if states[i].failed {
					allOK = false
					break
				}
			}
			if allOK {
				for ord := uint32(1); int(ord) < numTerms; ord++ {
					totalCnt := 0
					for w := range states {
						if len(states[w].counts) > int(ord) {
							totalCnt += states[w].counts[ord]
						}
					}
					if totalCnt == 0 {
						continue
					}
					b := add(column.Term(ord), nil, false)
					if b == nil {
						continue
					}
					b.count += totalCnt - 1
					b.metrics = make([]projectedMetricValue, nMetrics)
					base := int(ord) * nMetrics
					for mi, m := range p.metrics {
						dst := &b.metrics[mi]
						for w := range states {
							if len(states[w].metrics) <= base+mi {
								continue
							}
							src := &states[w].metrics[base+mi]
							if src.count == 0 {
								continue
							}
							switch m.kind {
							case "sum", "avg":
								dst.sum.add(src.sum.value)
								dst.count += src.count
							case "min":
								if dst.count == 0 || src.extreme < dst.extreme {
									dst.extreme = src.extreme
								}
								dst.count += src.count
							case "max":
								if dst.count == 0 || src.extreme > dst.extreme {
									dst.extreme = src.extreme
								}
								dst.count += src.count
							}
						}
					}
				}
				return
			}
		}
	}
	processOne := func(doc map[string]any, id string, pos int) {
		var numeric float64
		var projected bool
		if metricColumn != nil {
			numeric, projected, _ = metricColumn.FloatValue(pos)
		}
		var dv model.DocFieldValues
		if !projected {
			dv = idx.DocValues[id]
			for i, field := range p.metricFields {
				rawMetrics[i], _ = rootAggValue(doc, dv, field)
			}
		}
		accumulate := func(bucket *termBucket) {
			if bucket == nil || len(p.metrics) == 0 {
				return
			}
			if bucket.metrics == nil {
				bucket.metrics = make([]projectedMetricValue, len(p.metrics))
			}
			for i, metric := range p.metrics {
				value := &bucket.metrics[i]
				if projected {
					value.add(metric.kind, numeric)
					continue
				}
				if !addProjectedValues(value, metric.kind, rawMetrics[metric.valueSlot]) && metric.hasMissing {
					value.add(metric.kind, metric.missing)
				}
			}
		}
		if column != nil {
			if ordinal, ok := column.Ordinal(pos); ok {
				if ordinal == 0 {
					if hasMissingTerm {
						accumulate(add(missingTerm, nil, true))
					}
				} else {
					bucket := ordinalBuckets[ordinal]
					if bucket == nil {
						bucket = add(column.Term(ordinal), nil, false)
						ordinalBuckets[ordinal] = bucket
					} else {
						bucket.count++
					}
					accumulate(bucket)
				}
				return
			}
		}
		if projected {
			dv = idx.DocValues[id]
		}
		rawTerm, present := p.termValue(doc, dv, analysisIndex, cache)
		if present && visitProjectedTerms(rawTerm, ignoreAbove, limited, func(v any) {
			accumulate(add(v, nil, false))
		}) {
			return
		}
		if hasMissingTerm {
			accumulate(add(missingTerm, nil, true))
		}
	}
	if p.allDocs {
		for pos, id := range idx.Order {
			processOne(idx.Docs[id], id, pos)
		}
		return
	}
	for _, hit := range p.hits {
		processOne(hit.Doc, hit.ID, hit.Ordinal-1)
	}
}
