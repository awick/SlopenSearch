package search

import (
	"math"
	"reflect"
	"strings"
	"unsafe"

	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/painless"
)

type functionScoreKey struct {
	index *model.Index
	body  unsafe.Pointer
}

type scoreModeKind uint8

const (
	scoreModeMultiply scoreModeKind = iota
	scoreModeFirst
	scoreModeMax
	scoreModeMin
	scoreModeSum
	scoreModeAvg
)

type boostModeKind uint8

const (
	boostModeMultiply boostModeKind = iota
	boostModeReplace
	boostModeSum
	boostModeAvg
	boostModeMax
	boostModeMin
)

type scoreFnKind uint8

const (
	fnNone scoreFnKind = iota
	fnFieldValueFactor
	fnRandomScore
	fnScriptScore
	fnGeoDecay
	fnDateDecay
	fnNumericDecay
)

type preparedScoreFn struct {
	filter map[string]any
	weight float64
	kind   scoreFnKind

	// fnFieldValueFactor
	fvf *preparedFieldFactor

	// fnRandomScore
	seed int64

	// fnScriptScore
	scriptClause map[string]any
	script       *CompiledScript

	// decay functions (fnGeoDecay, fnDateDecay, fnNumericDecay)
	decayCurve      string
	decayField      string
	decayResolved   string
	decayDef        map[string]any
	geoDecay        *geoFunctionDecay
	geoCol          *model.GeoPointColumn
	numCol          *model.NumericSortColumn
	decayOrigin     float64
	decayDateOrigin int64
	decayScale      float64
	decayOffset     float64
	decayBy         float64
	decayLogBy      float64
	decayHasLogBy   bool
}

type preparedFunctionScore struct {
	inner         map[string]any
	innerMatchAll bool
	innerBoost    float64
	boost         float64
	scoreMode     scoreModeKind
	boostMode     boostModeKind
	maxBoost      float64
	hasMaxBoost   bool
	minScore      float64
	hasMinScore   bool
	functions     []preparedScoreFn
}

func (p *QueryPlan) functionScore(idx *model.Index, bm map[string]any) *preparedFunctionScore {
	if p == nil {
		return prepareFunctionScore(nil, idx, bm)
	}
	key := functionScoreKey{idx, reflect.ValueOf(bm).UnsafePointer()}
	if prepared := p.functionScores[key]; prepared != nil {
		return prepared
	}
	prepared := prepareFunctionScore(p, idx, bm)
	if p.functionScores == nil {
		p.functionScores = make(map[functionScoreKey]*preparedFunctionScore, 2)
	}
	p.functionScores[key] = prepared
	return prepared
}

func parseSimpleMatchAll(q map[string]any) (bool, float64) {
	if q == nil {
		return true, 1.0
	}
	if len(q) != 1 {
		return false, 0
	}
	raw, ok := q["match_all"]
	if !ok {
		return false, 0
	}
	if raw == nil {
		return true, 1.0
	}
	body, ok := raw.(map[string]any)
	if !ok {
		return false, 0
	}
	boost := 1.0
	for k, v := range body {
		switch k {
		case "boost":
			b, ok := jsonv.ToFloat(v)
			if !ok {
				return false, 0
			}
			boost = b
		case "_name":
			// Metadata only; no scoring impact.
		default:
			return false, 0
		}
	}
	return true, boost
}

func prepareFunctionScore(plan *QueryPlan, idx *model.Index, bm map[string]any) *preparedFunctionScore {
	p := &preparedFunctionScore{
		boost:      1.0,
		innerBoost: 1.0,
	}
	if inner, ok := bm["query"].(map[string]any); ok {
		p.inner = inner
		p.innerMatchAll, p.innerBoost = parseSimpleMatchAll(inner)
	} else {
		p.innerMatchAll = true
		p.innerBoost = 1.0
	}
	if b, ok := jsonv.ToFloat(bm["boost"]); ok {
		p.boost = b
	}
	switch s, _ := bm["score_mode"].(string); s {
	case "first":
		p.scoreMode = scoreModeFirst
	case "max":
		p.scoreMode = scoreModeMax
	case "min":
		p.scoreMode = scoreModeMin
	case "sum":
		p.scoreMode = scoreModeSum
	case "avg":
		p.scoreMode = scoreModeAvg
	default:
		p.scoreMode = scoreModeMultiply
	}
	switch s, _ := bm["boost_mode"].(string); s {
	case "replace":
		p.boostMode = boostModeReplace
	case "sum":
		p.boostMode = boostModeSum
	case "avg":
		p.boostMode = boostModeAvg
	case "max":
		p.boostMode = boostModeMax
	case "min":
		p.boostMode = boostModeMin
	default:
		p.boostMode = boostModeMultiply
	}
	if mb, ok := jsonv.ToFloat(bm["max_boost"]); ok {
		p.maxBoost = mb
		p.hasMaxBoost = true
	}
	if ms, ok := jsonv.ToFloat(bm["min_score"]); ok {
		p.minScore = ms
		p.hasMinScore = true
	}

	var singleFn [1]any
	functions := AsQueryList(bm["functions"])
	if len(functions) == 0 {
		if f, ok := bm["function"].(map[string]any); ok {
			singleFn[0] = f
			functions = singleFn[:]
		} else if hasScoreFunctionKey(bm) {
			singleFn[0] = bm
			functions = singleFn[:]
		}
	}

	denseCols := idx != nil && len(idx.Order) >= 512
	p.functions = make([]preparedScoreFn, 0, len(functions))
	for _, fnRaw := range functions {
		fn, ok := fnRaw.(map[string]any)
		if !ok {
			continue
		}
		pf := preparedScoreFn{weight: 1.0}
		if filter, ok := fn["filter"].(map[string]any); ok {
			pf.filter = filter
		}
		if w, ok := jsonv.ToFloat(fn["weight"]); ok {
			pf.weight = w
		}
		prepareScoreFnBody(plan, idx, fn, &pf, denseCols)
		p.functions = append(p.functions, pf)
	}
	return p
}

func prepareScoreFnBody(plan *QueryPlan, idx *model.Index, fn map[string]any, pf *preparedScoreFn, denseCols bool) {
	if fvfSpec, ok := fn["field_value_factor"].(map[string]any); ok {
		pf.kind = fnFieldValueFactor
		fvf := plan.fieldFactor(idx, fvfSpec)
		if denseCols && fvf.column == nil && fvf.resolved == fvf.field && !strings.HasPrefix(fvf.field, "_") && !fieldUnderNested(idx, fvf.field) {
			def, _ := mapping.FieldDef(idx, fvf.field)
			ft, _ := def["type"].(string)
			if floating, numeric := ordinalNumericType(ft); numeric {
				fvf.column = idx.SortNumericColumn(fvf.field, floating)
			}
		}
		pf.fvf = fvf
		return
	}
	if rs, ok := fn["random_score"].(map[string]any); ok {
		pf.kind = fnRandomScore
		seed := int64(0)
		if s, ok := rs["seed"]; ok {
			seed, _ = jsonv.ToInt64(s)
		}
		if seed == 0 {
			seed = 42
		}
		pf.seed = seed
		return
	}
	if ss, ok := fn["script_score"].(map[string]any); ok {
		pf.kind = fnScriptScore
		pf.scriptClause = ss
		return
	}
	for _, fnName := range [3]string{"gauss", "linear", "exp"} {
		decRaw, ok := fn[fnName].(map[string]any)
		if !ok {
			continue
		}
		field := ""
		var spec map[string]any
		for k, v := range decRaw {
			if k == "boost" || k == "_name" {
				continue
			}
			field = k
			spec, _ = v.(map[string]any)
			break
		}
		if field == "" || spec == nil {
			pf.kind = fnNone
			return
		}
		resolved := mapping.ResolveAliasField(idx, field)
		pf.decayCurve = fnName
		pf.decayField = field
		pf.decayResolved = resolved
		if geo := newGeoFunctionDecay(idx, field, spec); geo != nil {
			pf.kind = fnGeoDecay
			pf.geoDecay = geo
			if denseCols && resolved == field && !strings.HasPrefix(field, "_") && !fieldUnderNested(idx, field) {
				pf.geoCol = idx.GeoPointColumn(field, GeoPointOf)
			}
			return
		}
		def, _ := mapping.FieldDef(idx, field)
		ftype, _ := def["type"].(string)
		decayV := 0.5
		if d, ok := jsonv.ToFloat(spec["decay"]); ok {
			decayV = d
		}
		pf.decayDef = def
		pf.decayBy = decayV
		if decayV > 0 {
			pf.decayLogBy = math.Log(decayV)
			pf.decayHasLogBy = true
		}
		if ftype == "date" || ftype == "date_nanos" {
			pf.kind = fnDateDecay
			origin, ok := decayDateMillis(def, spec["origin"])
			if !ok {
				origin = 0
			}
			pf.decayDateOrigin = origin
			if s, ok := parseDecayDurationMillis(spec["scale"]); ok {
				pf.decayScale = s
			}
			if o, ok := parseDecayDurationMillis(spec["offset"]); ok {
				pf.decayOffset = o
			}
			return
		}
		pf.kind = fnNumericDecay
		if o, ok := jsonv.ToFloat(spec["origin"]); ok {
			pf.decayOrigin = o
		}
		if s, ok := jsonv.ToFloat(spec["scale"]); ok {
			pf.decayScale = s
		}
		if o, ok := jsonv.ToFloat(spec["offset"]); ok {
			pf.decayOffset = o
		}
		if denseCols && resolved == field && !strings.HasPrefix(field, "_") && !fieldUnderNested(idx, field) {
			if floating, numeric := ordinalNumericType(ftype); numeric {
				pf.numCol = idx.SortNumericColumn(field, floating)
			}
		}
		return
	}
	pf.kind = fnNone
}

func (pf *preparedScoreFn) eval(c *QueryCtx, baseScore float64) (float64, *apierr.Error) {
	switch pf.kind {
	case fnNone:
		return 1, nil
	case fnFieldValueFactor:
		return pf.fvf.score(c)
	case fnRandomScore:
		return pseudoRandom(c.ID, pf.seed), nil
	case fnScriptScore:
		cs := pf.script
		if cs == nil {
			var se *ScriptError
			var ae *apierr.Error
			cs, se, ae = c.prepareQueryScript(pf.scriptClause, "score")
			if se != nil || ae != nil {
				return 0, ScriptFailure(c.Idx, se, ae, true)
			}
			pf.script = cs
		}
		v, rerr := cs.Run(c, RunOpts{Score: float64(float32(baseScore))})
		if rerr != nil {
			return 0, ScriptShardError(c.Idx, rerr)
		}
		score := painless.F64(v)
		if score < 0 {
			return 0, ShardError(c.Idx, apierr.BadRequest("script score function must not produce negative scores, but got: ["+painless.FormatDouble(score)+"]"))
		}
		return float64(float32(score)), nil
	case fnGeoDecay:
		if pf.geoCol != nil && c.vals == nil && c.NestedRoot == nil && c.docOrdinal > 0 {
			lat, lon, ok := pf.geoCol.Point(c.docOrdinal - 1)
			if !ok {
				return 1, nil
			}
			return pf.geoDecay.scoreLatLon(pf.decayCurve, lat, lon), nil
		}
		vals, present := c.valuesResolved(pf.decayField, pf.decayResolved)
		if !present || len(vals) == 0 {
			return 1, nil
		}
		return pf.geoDecay.score(pf.decayCurve, vals[0]), nil
	case fnDateDecay:
		vals, present := c.valuesResolved(pf.decayField, pf.decayResolved)
		if !present || len(vals) == 0 {
			return 1, nil
		}
		val, ok := decayDateMillis(pf.decayDef, vals[0])
		if !ok {
			return 1, nil
		}
		dist := math.Abs(float64(val - pf.decayDateOrigin))
		return functionDecayScoreLog(pf.decayCurve, dist, pf.decayScale, pf.decayOffset, pf.decayBy, pf.decayLogBy, pf.decayHasLogBy), nil
	case fnNumericDecay:
		var val float64
		var present, handled bool
		if pf.numCol != nil && c.vals == nil && c.NestedRoot == nil && c.docOrdinal > 0 {
			val, present, handled = pf.numCol.FloatValue(c.docOrdinal - 1)
		}
		if !handled {
			vals, ok := c.valuesResolved(pf.decayField, pf.decayResolved)
			if !ok || len(vals) == 0 {
				return 1, nil
			}
			val, _ = jsonv.ToFloat(vals[0])
			present = true
		}
		if !present {
			return 1, nil
		}
		dist := math.Abs(val - pf.decayOrigin)
		return functionDecayScoreLog(pf.decayCurve, dist, pf.decayScale, pf.decayOffset, pf.decayBy, pf.decayLogBy, pf.decayHasLogBy), nil
	}
	return 1, nil
}

func (p *preparedFunctionScore) eval(c *QueryCtx) (bool, float64, *apierr.Error) {
	var base float64
	if p.innerMatchAll {
		base = p.innerBoost
	} else {
		matched, score, err := c.Eval(p.inner)
		if err != nil {
			return false, 0, err
		}
		if !matched {
			return false, 0, nil
		}
		base = score
	}
	base *= p.boost

	finalScore := 1.0
	if len(p.functions) == 1 && p.functions[0].filter == nil {
		pf := &p.functions[0]
		fv, ferr := pf.eval(c, base)
		if ferr != nil {
			return false, 0, ferr
		}
		if p.scoreMode == scoreModeAvg {
			if pf.weight != 0 {
				finalScore = fv
			} else {
				finalScore = 0
			}
		} else {
			finalScore = fv * pf.weight
		}
	} else if len(p.functions) > 0 {
		type appliedFunction struct {
			value  float64
			weight float64
		}
		var inline [4]appliedFunction
		applied := inline[:0]
		for i := range p.functions {
			pf := &p.functions[i]
			if pf.filter != nil {
				fm, _, ferr := c.Eval(pf.filter)
				if ferr != nil {
					return false, 0, ferr
				}
				if !fm {
					continue
				}
			}
			fv, ferr := pf.eval(c, base)
			if ferr != nil {
				return false, 0, ferr
			}
			applied = append(applied, appliedFunction{value: fv, weight: pf.weight})
		}
		if len(applied) > 0 {
			switch p.scoreMode {
			case scoreModeFirst:
				finalScore = applied[0].value * applied[0].weight
			case scoreModeMax:
				finalScore = applied[0].value * applied[0].weight
				for _, a := range applied[1:] {
					if v := a.value * a.weight; v > finalScore {
						finalScore = v
					}
				}
			case scoreModeMin:
				finalScore = applied[0].value * applied[0].weight
				for _, a := range applied[1:] {
					if v := a.value * a.weight; v < finalScore {
						finalScore = v
					}
				}
			case scoreModeSum:
				finalScore = 0
				for _, a := range applied {
					finalScore += a.value * a.weight
				}
			case scoreModeAvg:
				weighted, totalWeight := 0.0, 0.0
				for _, a := range applied {
					weighted += a.value * a.weight
					totalWeight += a.weight
				}
				if totalWeight != 0 {
					finalScore = weighted / totalWeight
				} else {
					finalScore = 0
				}
			default:
				finalScore = 1
				for _, a := range applied {
					finalScore *= a.value * a.weight
				}
			}
		}
	}

	var combined float64
	switch p.boostMode {
	case boostModeReplace:
		combined = finalScore
	case boostModeSum:
		combined = base + finalScore
	case boostModeAvg:
		combined = (base + finalScore) / 2
	case boostModeMax:
		combined = math.Max(base, finalScore)
	case boostModeMin:
		combined = math.Min(base, finalScore)
	default:
		combined = base * finalScore
	}
	if p.hasMaxBoost && combined > p.maxBoost {
		combined = p.maxBoost
	}
	if p.hasMinScore && combined < p.minScore {
		return false, 0, nil
	}
	return true, combined, nil
}
