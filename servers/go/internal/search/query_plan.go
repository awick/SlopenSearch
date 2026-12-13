package search

import (
	"reflect"
	"unsafe"

	"slopensearch/internal/analysis"
	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

// QueryPlan reuses query data across documents within one search request.
// It is used while the request holds the index state lock.
type QueryPlan struct {
	keywordTerms map[termsListKey]map[string]struct{}
	phrases      map[phraseKey]phraseQuery
	scripts      map[queryScriptKey]*CompiledScript
	geoDecay     map[geoDecayKey]*geoFunctionDecay
	fieldFactors map[fieldFactorKey]*preparedFieldFactor
	knnResults   map[knnPlanKey]knnPlanResult
	fieldInfos   map[fieldInfoKey]cachedFieldInfo
	docCtx       QueryCtx
}

type fieldInfoKey struct {
	index *model.Index
	field string
}

type cachedFieldInfo struct {
	resolved string
	def      map[string]any
	exists   bool
	typ      string
	notIdx   bool
	noDV     bool
}

func (c *QueryCtx) fieldInfo(field string) cachedFieldInfo {
	if c.plan != nil {
		key := fieldInfoKey{c.Idx, field}
		if info, ok := c.plan.fieldInfos[key]; ok {
			return info
		}
		def, exists := mapping.FieldDef(c.Idx, field)
		resolved := field
		if exists {
			if t, _ := def["type"].(string); t == "alias" {
				resolved = mapping.ResolveAliasField(c.Idx, field)
			}
		}
		info := cachedFieldInfo{resolved: resolved, def: def, exists: exists}
		if exists {
			info.typ, _ = def["type"].(string)
			if iv, ok := def["index"].(bool); ok && !iv {
				info.notIdx = true
			}
			if dv, ok := def["doc_values"].(bool); ok && !dv {
				info.noDV = true
			}
		}
		if c.plan.fieldInfos == nil {
			c.plan.fieldInfos = make(map[fieldInfoKey]cachedFieldInfo, 4)
		}
		c.plan.fieldInfos[key] = info
		return info
	}
	def, exists := mapping.FieldDef(c.Idx, field)
	resolved := field
	if exists {
		if t, _ := def["type"].(string); t == "alias" {
			resolved = mapping.ResolveAliasField(c.Idx, field)
		}
	}
	info := cachedFieldInfo{resolved: resolved, def: def, exists: exists}
	if exists {
		info.typ, _ = def["type"].(string)
		if iv, ok := def["index"].(bool); ok && !iv {
			info.notIdx = true
		}
		if dv, ok := def["doc_values"].(bool); ok && !dv {
			info.noDV = true
		}
	}
	return info
}

type phraseKey struct {
	index    *model.Index
	analyzer string
	text     string
}

type phraseQuery struct {
	tokens      []analysis.Token
	synonyms    [][]string
	hasSynonyms bool
}

func (c *QueryCtx) preparePhrase(analyzer, text string) phraseQuery {
	key := phraseKey{c.Idx, analyzer, text}
	if c.plan != nil {
		if phrase, ok := c.plan.phrases[key]; ok {
			return phrase
		}
	}
	idx := mapping.AnalysisIndex(c.Idx)
	alternatives, hasSynonyms := analysis.SynonymAlternatives(idx, analyzer, text)
	phrase := phraseQuery{synonyms: alternatives, hasSynonyms: hasSynonyms}
	if !hasSynonyms {
		phrase.tokens = analysis.Tokens(idx, analyzer, text)
	}
	if c.plan != nil {
		if c.plan.phrases == nil {
			c.plan.phrases = make(map[phraseKey]phraseQuery)
		}
		c.plan.phrases[key] = phrase
	}
	return phrase
}

type queryScriptKey struct {
	clause  unsafe.Pointer
	context string
}

func (c *QueryCtx) prepareQueryScript(clause map[string]any, context string) (*CompiledScript, *ScriptError, *apierr.Error) {
	if c.plan == nil {
		return PrepareScript(clause["script"], context)
	}
	// Keep the clause identity so equal sources with different params stay distinct.
	key := queryScriptKey{reflect.ValueOf(clause).UnsafePointer(), context}
	if script := c.plan.scripts[key]; script != nil {
		return script, nil, nil
	}
	script, se, ae := PrepareScript(clause["script"], context)
	if script != nil {
		if c.plan.scripts == nil {
			c.plan.scripts = make(map[queryScriptKey]*CompiledScript)
		}
		c.plan.scripts[key] = script
	}
	return script, se, ae
}

type termsListKey struct {
	index *model.Index
	field string
	first *any
	count int
}

func (p *QueryPlan) ForDoc(idx *model.Index, id string, doc map[string]any) *QueryCtx {
	return p.ForDocOrdinal(idx, id, doc, 0)
}

func (p *QueryPlan) ForDocOrdinal(idx *model.Index, id string, doc map[string]any, ordinal int) *QueryCtx {
	p.docCtx = QueryCtx{
		Idx:        idx,
		ID:         id,
		Doc:        doc,
		plan:       p,
		docOrdinal: ordinal,
	}
	if _, ok := idx.DocValues[id]; !ok {
		pc := mapping.NewParseContext(idx, id)
		pc.Doc = doc
		if err := pc.BuildDocValues(); err == nil {
			p.docCtx.vals = pc.Values
		}
	}
	return &p.docCtx
}

func (p *QueryPlan) keywordTermSet(idx *model.Index, field string, list []any) map[string]struct{} {
	// Inline terms are immutable while evaluating the request. The address
	// distinguishes clauses even when they use the same field and list size.
	key := termsListKey{idx, field, &list[0], len(list)}
	if set, ok := p.keywordTerms[key]; ok {
		return set
	}
	if p.keywordTerms == nil {
		p.keywordTerms = make(map[termsListKey]map[string]struct{})
	}
	set := make(map[string]struct{}, len(list))
	for _, value := range list {
		if _, invalid := value.(map[string]any); invalid {
			// The evaluator may match an earlier term before reaching the error.
			p.keywordTerms[key] = nil
			return nil
		}
		term, _ := jsonv.ScalarString(value)
		set[mapping.NormalizeQueryValue(idx, field, term)] = struct{}{}
	}
	p.keywordTerms[key] = set
	return set
}
