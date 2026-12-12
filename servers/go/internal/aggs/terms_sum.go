package aggs

import (
	"strings"

	"slopensearch/internal/analysis"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

// termsSumPlan lets a keyword terms aggregation with a single numeric sum
// consume just the two fields it needs, directly from the matched hits.
type termsSumPlan struct {
	hits          []Hit
	termRoot      string
	termChild     string
	termRootText  bool
	termFielddata bool
	termAnalyzer  string
	sumField      string
	sumName       string
	sumSpec       map[string]any
}

func prepareTermsSum(aggs map[string]any, hits []Hit, idx *model.Index, pathPrefix string, typed bool) *termsSumPlan {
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
	if len(sub) != 1 {
		return nil
	}
	var sumName string
	var spec map[string]any
	for name, raw := range sub {
		metric, _ := raw.(map[string]any)
		spec, _ = metric["sum"].(map[string]any)
		if len(metric) != 1 || strings.ContainsAny(name, "[]>") {
			return nil
		}
		sumName = name
	}
	sumField, _ := spec["field"].(string)
	if _, scripted := spec["script"]; scripted || sumField == "" || strings.Contains(sumField, ".") || strings.HasPrefix(sumField, "_") {
		return nil
	}
	sumDef, _ := mapping.FieldDef(idx, sumField)
	sumType, _ := sumDef["type"].(string)
	if sumType == "date" || (!mapping.IsNumericType(sumType) && !mapping.IsIntegerKind(sumType)) ||
		validateMetricParams("sum", spec, commonMetricParams) != nil || metricUnsupported(idx, sumField, "sum", "") != nil {
		return nil
	}
	for _, hit := range hits {
		if _, nested := hit.Doc["__slop_nested_ctx"]; nested {
			return nil
		}
		if _, prepared := hit.Doc["__slop_id"]; prepared || hit.Idx != idx || hit.ID == "" {
			return nil
		}
	}
	if typed {
		sumName = "sum#" + sumName
	}
	fielddata, _ := rootDef["fielddata"].(bool)
	analyzer, _ := rootDef["analyzer"].(string)
	return &termsSumPlan{
		hits: hits, termRoot: root, termChild: child, termRootText: rootType == "text",
		termFielddata: fielddata, termAnalyzer: analyzer, sumField: sumField, sumName: sumName, sumSpec: spec,
	}
}

func rootAggValue(source map[string]any, indexed map[string][]any, field string) (any, bool) {
	if vals, ok := indexed[field]; ok {
		switch len(vals) {
		case 0:
			return nil, false
		case 1:
			return vals[0], true
		default:
			return vals, true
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

func (p *termsSumPlan) termValue(doc map[string]any, dv map[string][]any, idx *analysis.Index, cache map[string][]any) (any, bool) {
	var raw any
	var present bool
	if !p.termRootText {
		raw, present = rootAggValue(doc, dv, p.termRoot)
	} else if vals, indexed := dv[p.termRoot]; indexed && p.termFielddata {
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
	} else {
		raw, present = doc[p.termRoot]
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

func addProjectedSum(sum *compensatedSum, raw any) bool {
	switch v := raw.(type) {
	case nil:
		return false
	case []any:
		seen := false
		for _, item := range v {
			if addProjectedSum(sum, item) {
				seen = true
			}
		}
		return seen
	default:
		if n, ok := jsonv.ToFloat(v); ok {
			sum.add(n)
		}
		return true
	}
}

func (p *termsSumPlan) collect(idx *model.Index, ignoreAbove int, limited bool, missingTerm any, hasMissingTerm bool,
	add func(any, map[string]any, bool) *termBucket) {
	analysisIndex := mapping.AnalysisIndex(idx)
	cache := make(map[string][]any)
	missingSum, hasMissingSum := metricMissingValue(p.sumSpec)
	for _, hit := range p.hits {
		dv := idx.DocValues[hit.ID]
		rawTerm, present := p.termValue(hit.Doc, dv, analysisIndex, cache)
		rawSum, _ := rootAggValue(hit.Doc, dv, p.sumField)
		accumulate := func(bucket *termBucket) {
			if bucket == nil {
				return
			}
			if !addProjectedSum(&bucket.sum, rawSum) && hasMissingSum {
				if n, ok := jsonv.ToFloat(missingSum); ok {
					bucket.sum.add(n)
				}
			}
		}
		if present && visitProjectedTerms(rawTerm, ignoreAbove, limited, func(v any) {
			accumulate(add(v, nil, false))
		}) {
			continue
		}
		if hasMissingTerm {
			accumulate(add(missingTerm, nil, true))
		}
	}
}
