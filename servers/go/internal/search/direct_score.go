package search

import (
	"math"
	"runtime"
	"sort"
	"sync"

	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/painless"
)

// boundColOp is a pre-bound instruction for the columnar float64 score VM.
type boundColOp struct {
	kind       painless.ColumnarOpKind
	f64        float64
	numCol     *model.NumericSortColumn
	geoCol     *model.GeoPointColumn
	decayCurve uint8 // 0=Gauss, 1=Exp, 2=Linear
	latRad     float64
	latCos     float64
	lon        float64
	offset     float64
	scaling    float64
	// For direct field_value_factor mode:
	fvfFactor   float64
	fvfModifier uint8 // 0=none, 1=log, 2=log1p, 3=log2p, 4=ln, 5=ln1p, 6=ln2p, 7=square, 8=sqrt, 9=reciprocal
	fvfMissing  float64
	hasMissing  bool
}

const (
	decayCurveGauss  uint8 = 0
	decayCurveExp    uint8 = 1
	decayCurveLinear uint8 = 2
)

// DirectScore executes a match_all + script_score or function_score query
// directly over cached NumericSortColumn and GeoPointColumn slices in parallel
// across GOMAXPROCS workers, with zero per-doc heap allocations.
type DirectScore struct {
	ops          []boundColOp
	baseScore    float64
	boost        float64
	hasBoost     bool
	minScore     float64
	hasMinScore  bool
	boostMode    string // "multiply", "replace", "sum", "avg", "max", "min"
	maxBoost     float64
	hasMaxBoost  bool
	isScript     bool // script_score (rejects negative/NaN)
	isExpression bool // expression script (missing numeric/geo treated as 0)
	isFVF        bool // field_value_factor direct mode
	fvfOp        boundColOp
}

// PrepareDirectScore compiles a top-level match_all script_score or
// function_score query into a parallel columnar evaluator when all referenced
// fields are backed by cached numeric or geo_point columns.
func PrepareDirectScore(idx *model.Index, query map[string]any) (*DirectScore, bool) {
	if idx == nil || len(query) != 1 || len(idx.Order) < 64 {
		return nil, false
	}
	if sm, ok := query["script_score"].(map[string]any); ok {
		return prepareDirectScriptScore(idx, sm)
	}
	if fm, ok := query["function_score"].(map[string]any); ok {
		return prepareDirectFunctionScore(idx, fm)
	}
	return nil, false
}

func prepareDirectScriptScore(idx *model.Index, bm map[string]any) (*DirectScore, bool) {
	inner, ok := bm["query"].(map[string]any)
	if !ok {
		return nil, false
	}
	innerMatchAll, innerBoost := parseSimpleMatchAll(inner)
	if !innerMatchAll {
		return nil, false
	}
	rawScript := bm["script"]
	if rawScript == nil {
		return nil, false
	}
	if sm, ok := rawScript.(map[string]any); ok && sm["lang"] == "knn" {
		return nil, false
	}
	ops, isExpr, ok := compileAndBindScript(idx, rawScript, true)
	if !ok {
		return nil, false
	}
	ds := &DirectScore{
		ops:          ops,
		baseScore:    float64(float32(innerBoost)),
		boostMode:    "replace",
		isScript:     true,
		isExpression: isExpr,
	}
	if b, ok := jsonv.ToFloat(bm["boost"]); ok {
		ds.boost = b
		ds.hasBoost = true
	}
	if ms, ok := jsonv.ToFloat(bm["min_score"]); ok {
		ds.minScore = ms
		ds.hasMinScore = true
	}
	return ds, true
}

func prepareDirectFunctionScore(idx *model.Index, bm map[string]any) (*DirectScore, bool) {
	inner, ok := bm["query"].(map[string]any)
	if !ok {
		return nil, false
	}
	innerMatchAll, innerBoost := parseSimpleMatchAll(inner)
	if !innerMatchAll {
		return nil, false
	}
	// Reject unsupported extra keys or multi-function combinations.
	for k := range bm {
		switch k {
		case "query", "functions", "field_value_factor", "gauss", "exp", "linear",
			"boost_mode", "score_mode", "max_boost", "min_score", "boost":
		default:
			return nil, false
		}
	}
	boostMode, _ := bm["boost_mode"].(string)
	if boostMode == "" {
		boostMode = "multiply"
	}
	switch boostMode {
	case "multiply", "replace", "sum", "avg", "max", "min":
	default:
		return nil, false
	}

	ds := &DirectScore{
		baseScore: innerBoost,
		boostMode: boostMode,
	}
	if b, ok := jsonv.ToFloat(bm["boost"]); ok {
		ds.boost = b
		ds.hasBoost = true
	}
	if mb, ok := jsonv.ToFloat(bm["max_boost"]); ok {
		ds.maxBoost = mb
		ds.hasMaxBoost = true
	}
	if ms, ok := jsonv.ToFloat(bm["min_score"]); ok {
		ds.minScore = ms
		ds.hasMinScore = true
	}

	// Case 1: functions: [ { script_score: { script: ... } } ]
	if rawFuncs, hasFuncs := bm["functions"]; hasFuncs {
		flist, ok := rawFuncs.([]any)
		if !ok || len(flist) != 1 {
			return nil, false
		}
		fnObj, ok := flist[0].(map[string]any)
		if !ok || len(fnObj) != 1 {
			return nil, false
		}
		ss, ok := fnObj["script_score"].(map[string]any)
		if !ok || ss["script"] == nil {
			return nil, false
		}
		ops, isExpr, ok := compileAndBindScript(idx, ss["script"], false)
		if !ok {
			return nil, false
		}
		ds.ops = ops
		ds.isExpression = isExpr
		return ds, true
	}

	// Case 2: top-level field_value_factor
	if fvfRaw, hasFVF := bm["field_value_factor"].(map[string]any); hasFVF {
		pf := parseFieldFactor(idx, fvfRaw)
		if pf.resolved != pf.field || !pf.mapped || fieldUnderNested(idx, pf.field) {
			return nil, false
		}
		def, _ := mapping.FieldDef(idx, pf.field)
		ft, _ := def["type"].(string)
		floating, numeric := ordinalNumericType(ft)
		if !numeric {
			return nil, false
		}
		col := idx.SortNumericColumn(pf.field, floating)
		if !col.AllSingle() {
			return nil, false
		}
		var mod uint8
		switch pf.modifier {
		case "", "none":
			mod = 0
		case "log":
			mod = 1
		case "log1p":
			mod = 2
		case "log2p":
			mod = 3
		case "ln":
			mod = 4
		case "ln1p":
			mod = 5
		case "ln2p":
			mod = 6
		case "square":
			mod = 7
		case "sqrt":
			mod = 8
		case "reciprocal":
			mod = 9
		default:
			return nil, false
		}
		ds.isFVF = true
		ds.fvfOp = boundColOp{
			numCol:      col,
			fvfFactor:   pf.factor,
			fvfModifier: mod,
			fvfMissing:  pf.missing,
			hasMissing:  pf.hasMissing,
		}
		return ds, true
	}

	// Case 3: top-level gauss / exp / linear geo decay
	for _, curveName := range []string{"gauss", "exp", "linear"} {
		decayMap, ok := bm[curveName].(map[string]any)
		if !ok || len(decayMap) != 1 {
			continue
		}
		field, rawSpec, _ := singleEntry(decayMap)
		spec, ok := rawSpec.(map[string]any)
		if !ok || field == "" || fieldUnderNested(idx, field) {
			return nil, false
		}
		def, mapped := mapping.FieldDef(idx, field)
		if !mapped || def["type"] != "geo_point" {
			return nil, false
		}
		originS, ok1 := spec["origin"].(string)
		scaleS, ok2 := spec["scale"].(string)
		if !ok1 || !ok2 {
			return nil, false
		}
		offsetS, _ := spec["offset"].(string)
		if offsetS == "" {
			offsetS = "0m"
		}
		decayVal := 0.5
		if dv, ok := jsonv.ToFloat(spec["decay"]); ok {
			decayVal = dv
		}
		if decayVal <= 0 || decayVal >= 1 {
			return nil, false
		}
		curveCap := "Gauss"
		curveID := decayCurveGauss
		if curveName == "exp" {
			curveCap = "Exp"
			curveID = decayCurveExp
		} else if curveName == "linear" {
			curveCap = "Linear"
			curveID = decayCurveLinear
		}
		dp := decayParamsFor("Geo", curveCap, []any{originS, scaleS, offsetS, decayVal}, 0)
		if dp.err != nil {
			return nil, false
		}
		geoCol := idx.GeoPointColumn(field, GeoPointOf)
		if geoCol == nil {
			return nil, false
		}
		ds.ops = []boundColOp{{
			kind:       painless.ColGeoDecay,
			geoCol:     geoCol,
			decayCurve: curveID,
			latRad:     dp.latRad,
			latCos:     dp.latCos,
			lon:        dp.lon,
			offset:     dp.offset,
			scaling:    dp.scaling,
		}}
		return ds, true
	}

	return nil, false
}

func compileAndBindScript(idx *model.Index, raw any, topLevelScriptScore bool) ([]boundColOp, bool, bool) {
	cs, se, ae := PrepareScript(raw, "score")
	if se != nil || ae != nil || cs == nil {
		return nil, false, false
	}
	var rawOps []painless.ColumnarOp
	var ok bool
	isExpr := false
	if cs.Ex != nil {
		rawOps, ok = cs.Ex.CompileColumnar()
		isExpr = true
	} else if cs.pl != nil {
		rawOps, ok = cs.pl.s.CompileColumnar(topLevelScriptScore)
	}
	if !ok || len(rawOps) == 0 {
		return nil, false, false
	}
	params := cs.spec.Params
	bound := make([]boundColOp, len(rawOps))
	for i, op := range rawOps {
		bo := boundColOp{kind: op.Kind, f64: op.F64}
		switch op.Kind {
		case painless.ColParam:
			pv, exists := params[op.Param]
			if !exists {
				return nil, false, false
			}
			f, ok := jsonv.ToFloat(pv)
			if !ok {
				return nil, false, false
			}
			bo.kind = painless.ColConst
			bo.f64 = f
		case painless.ColNumField:
			resolved := mapping.ResolveAliasField(idx, op.Field)
			if fieldUnderNested(idx, resolved) {
				return nil, false, false
			}
			def, mapped := mapping.FieldDef(idx, resolved)
			if !mapped {
				return nil, false, false
			}
			ft, _ := def["type"].(string)
			floating, numeric := ordinalNumericType(ft)
			if !numeric {
				return nil, false, false
			}
			col := idx.SortNumericColumn(resolved, floating)
			if !col.AllSingle() {
				return nil, false, false
			}
			bo.numCol = col
		case painless.ColGeoLat, painless.ColGeoLon:
			resolved := mapping.ResolveAliasField(idx, op.Field)
			if fieldUnderNested(idx, resolved) {
				return nil, false, false
			}
			def, mapped := mapping.FieldDef(idx, resolved)
			if !mapped || def["type"] != "geo_point" {
				return nil, false, false
			}
			geoCol := idx.GeoPointColumn(resolved, GeoPointOf)
			if geoCol == nil {
				return nil, false, false
			}
			bo.geoCol = geoCol
		case painless.ColGeoDecay:
			resolved := mapping.ResolveAliasField(idx, op.Field)
			if fieldUnderNested(idx, resolved) {
				return nil, false, false
			}
			def, mapped := mapping.FieldDef(idx, resolved)
			if !mapped || def["type"] != "geo_point" {
				return nil, false, false
			}
			originS := op.OriginLit
			if op.OriginParam != "" {
				s, ok := params[op.OriginParam].(string)
				if !ok {
					return nil, false, false
				}
				originS = s
			}
			scaleS := op.ScaleLit
			if op.ScaleParam != "" {
				s, ok := params[op.ScaleParam].(string)
				if !ok {
					return nil, false, false
				}
				scaleS = s
			}
			offsetS := op.OffsetLit
			if op.OffsetParam != "" {
				s, ok := params[op.OffsetParam].(string)
				if !ok {
					return nil, false, false
				}
				offsetS = s
			}
			decayVal := op.DecayLit
			if !op.HasDecayLit {
				f, ok := jsonv.ToFloat(params[op.DecayParam])
				if !ok {
					return nil, false, false
				}
				decayVal = f
			}
			dp := decayParamsFor("Geo", op.DecayCurve, []any{originS, scaleS, offsetS, decayVal}, 0)
			if dp.err != nil {
				return nil, false, false
			}
			geoCol := idx.GeoPointColumn(resolved, GeoPointOf)
			if geoCol == nil {
				return nil, false, false
			}
			bo.geoCol = geoCol
			bo.latRad = dp.latRad
			bo.latCos = dp.latCos
			bo.lon = dp.lon
			bo.offset = dp.offset
			bo.scaling = dp.scaling
			switch op.DecayCurve {
			case "Exp":
				bo.decayCurve = decayCurveExp
			case "Linear":
				bo.decayCurve = decayCurveLinear
			default:
				bo.decayCurve = decayCurveGauss
			}
		}
		bound[i] = bo
	}
	return bound, isExpr, true
}

func (ds *DirectScore) evalDoc(ord int, stack []float64) (float64, bool) {
	var fnScore float64
	if ds.isFVF {
		op := ds.fvfOp
		v, present, ok := op.numCol.FloatValue(ord)
		if !ok {
			return 0, false
		}
		if !present {
			if !op.hasMissing {
				return 0, false
			}
			v = op.fvfMissing
		}
		r := v * op.fvfFactor
		switch op.fvfModifier {
		case 1:
			r = math.Log10(r)
		case 2:
			r = math.Log10(1 + r)
		case 3:
			r = math.Log10(2 + r)
		case 4:
			r = math.Log(r)
		case 5:
			r = math.Log(1 + r)
		case 6:
			r = math.Log(2 + r)
		case 7:
			r = r * r
		case 8:
			r = math.Sqrt(r)
		case 9:
			r = 1 / r
		}
		if math.IsNaN(r) || math.IsInf(r, 0) {
			return 0, false
		}
		fnScore = r
	} else {
		sp := 0
		base := ds.baseScore
		for i := range ds.ops {
			op := &ds.ops[i]
			switch op.kind {
			case painless.ColConst:
				stack[sp] = op.f64
				sp++
			case painless.ColScore:
				stack[sp] = base
				sp++
			case painless.ColNumField:
				v, present, ok := op.numCol.FloatValue(ord)
				if !ok {
					return 0, false
				}
				if !present {
					if ds.isExpression {
						v = 0
					} else {
						return 0, false
					}
				}
				stack[sp] = v
				sp++
			case painless.ColGeoLat:
				lat, _, present := op.geoCol.Point(ord)
				if !present {
					if ds.isExpression {
						lat = 0
					} else {
						return 0, false
					}
				}
				stack[sp] = quantizeLat(lat)
				sp++
			case painless.ColGeoLon:
				_, lon, present := op.geoCol.Point(ord)
				if !present {
					if ds.isExpression {
						lon = 0
					} else {
						return 0, false
					}
				}
				stack[sp] = quantizeLon(lon)
				sp++
			case painless.ColGeoDecay:
				lat, lon, present := op.geoCol.Point(ord)
				if !present {
					if ds.isScript {
						return 0, false
					}
					stack[sp] = 1.0
					sp++
					continue
				}
				qlat, qlon := quantizeLat(lat), quantizeLon(lon)
				dist := arcDistanceFrom(op.latRad, op.latCos, op.lon, qlat, qlon)
				if dist > op.offset {
					dist -= op.offset
				} else {
					dist = 0
				}
				var sc float64
				switch op.decayCurve {
				case decayCurveLinear:
					sc = (op.scaling - dist) / op.scaling
					if sc < 0 {
						sc = 0
					}
				case decayCurveExp:
					sc = math.Exp(op.scaling * dist)
				default:
					sc = math.Exp(0.5 * dist * dist / op.scaling)
				}
				stack[sp] = sc
				sp++
			case painless.ColAdd:
				sp--
				stack[sp-1] += stack[sp]
			case painless.ColSub:
				sp--
				stack[sp-1] -= stack[sp]
			case painless.ColMul:
				sp--
				stack[sp-1] *= stack[sp]
			case painless.ColDiv:
				sp--
				stack[sp-1] /= stack[sp]
			case painless.ColNeg:
				stack[sp-1] = -stack[sp-1]
			case painless.ColAbs:
				stack[sp-1] = math.Abs(stack[sp-1])
			case painless.ColLog:
				stack[sp-1] = math.Log(stack[sp-1])
			case painless.ColLog1p:
				stack[sp-1] = math.Log1p(stack[sp-1])
			case painless.ColLog10:
				stack[sp-1] = math.Log10(stack[sp-1])
			case painless.ColSqrt:
				stack[sp-1] = math.Sqrt(stack[sp-1])
			case painless.ColExp:
				stack[sp-1] = math.Exp(stack[sp-1])
			case painless.ColFloor:
				stack[sp-1] = math.Floor(stack[sp-1])
			case painless.ColCeil:
				stack[sp-1] = math.Ceil(stack[sp-1])
			case painless.ColRound:
				stack[sp-1] = math.Round(stack[sp-1])
			case painless.ColPow:
				sp--
				stack[sp-1] = math.Pow(stack[sp-1], stack[sp])
			case painless.ColMin:
				sp--
				if stack[sp] < stack[sp-1] {
					stack[sp-1] = stack[sp]
				}
			case painless.ColMax:
				sp--
				if stack[sp] > stack[sp-1] {
					stack[sp-1] = stack[sp]
				}
			case painless.ColCastInt:
				stack[sp-1] = float64(int32(stack[sp-1]))
			case painless.ColCastLong:
				stack[sp-1] = float64(int64(stack[sp-1]))
			}
		}
		if sp != 1 {
			return 0, false
		}
		fnScore = stack[0]
	}

	if ds.isScript {
		if fnScore < 0 || math.IsNaN(fnScore) {
			return 0, false
		}
		sc := float64(float32(fnScore))
		if ds.hasBoost {
			sc = float64(float32(sc * ds.boost))
		}
		return sc, true
	}

	// function_score combine + boost_mode
	if ds.hasMaxBoost && fnScore > ds.maxBoost {
		fnScore = ds.maxBoost
	}
	var sc float64
	switch ds.boostMode {
	case "replace":
		sc = fnScore
	case "sum":
		sc = ds.baseScore + fnScore
	case "avg":
		sc = (ds.baseScore + fnScore) * 0.5
	case "max":
		sc = math.Max(ds.baseScore, fnScore)
	case "min":
		sc = math.Min(ds.baseScore, fnScore)
	default: // multiply
		sc = ds.baseScore * fnScore
	}
	if math.IsNaN(sc) {
		return 0, false
	}
	if ds.hasBoost {
		sc *= ds.boost
	}
	return sc, true
}

// EvalTopScores evaluates DirectScore over all live documents in parallel
// across GOMAXPROCS workers. Returns (hits, total, true) on success, or
// (nil, 0, false) if any document requires fallback to the general evaluator.
func (ds *DirectScore) EvalTopScores(
	idx *model.Index,
	limit int,
	allLive bool,
	hasPending bool,
	hasReqMinScore bool,
	reqMinScore float64,
) ([]MultiHit, int, bool) {
	n := len(idx.Order)
	if n == 0 {
		return nil, 0, true
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if n < 4096 || workers <= 1 {
		workers = 1
	}

	type workerOut struct {
		heap   ordScoreHeap
		total  int
		failed bool
	}
	outs := make([]workerOut, workers)
	chunk := (n + workers - 1) / workers
	order := idx.Order

	runChunk := func(wi, start, end int) {
		var stack [32]float64
		h := make(ordScoreHeap, 0, limit)
		total := 0
		minHeapScore := -math.MaxFloat64
		for ord := start; ord < end; ord++ {
			if !allLive {
				id := order[ord]
				if _, live := idx.Docs[id]; !live {
					continue
				}
				if hasPending {
					if _, pending := idx.Pending[id]; pending {
						continue
					}
				}
			}
			sc, ok := ds.evalDoc(ord, stack[:])
			if !ok {
				outs[wi].failed = true
				return
			}
			if ds.hasMinScore && sc < ds.minScore {
				continue
			}
			if hasReqMinScore && !(sc >= reqMinScore) {
				continue
			}
			total++
			if limit == 0 {
				continue
			}
			if len(h) < limit {
				h = append(h, ordScoreEntry{ord: int32(ord), score: sc, pos: ord})
				if len(h) == limit {
					h.init()
					minHeapScore = h[0].score
				}
			} else if sc > minHeapScore {
				h[0] = ordScoreEntry{ord: int32(ord), score: sc, pos: ord}
				h.siftDown(0)
				minHeapScore = h[0].score
			}
		}
		outs[wi] = workerOut{heap: h, total: total}
	}

	if workers == 1 {
		runChunk(0, 0, n)
	} else {
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			start := w * chunk
			if start >= n {
				break
			}
			end := start + chunk
			if end > n {
				end = n
			}
			wg.Add(1)
			go func(wi, s, e int) {
				defer wg.Done()
				runChunk(wi, s, e)
			}(w, start, end)
		}
		wg.Wait()
	}

	total := 0
	merged := make(ordScoreHeap, 0, limit*workers)
	for i := range outs {
		if outs[i].failed {
			return nil, 0, false
		}
		total += outs[i].total
		merged = append(merged, outs[i].heap...)
	}
	if len(merged) == 0 {
		return nil, total, true
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].score != merged[j].score {
			return merged[i].score > merged[j].score
		}
		return merged[i].pos < merged[j].pos
	})
	if len(merged) > limit {
		merged = merged[:limit]
	}
	hits := make([]MultiHit, len(merged))
	for i, e := range merged {
		hits[i] = MultiHit{
			Idx:        idx,
			Id:         order[e.ord],
			Score:      e.score,
			DocOrdinal: int(e.ord) + 1,
		}
	}
	return hits, total, true
}
