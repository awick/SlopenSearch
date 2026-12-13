package search

import (
	"math"
	"reflect"
	"unsafe"

	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/model"
	"slopensearch/internal/painless"
)

func (c *QueryCtx) evalScriptQuery(body any) (bool, float64, *apierr.Error) {
	bm, ok := body.(map[string]any)
	if !ok {
		return false, 0, apierr.Parsing("[script] query malformed")
	}
	boost := 1.0
	if b, ok := jsonv.ToFloat(bm["boost"]); ok {
		boost = b
	}
	cs, se, ae := c.prepareQueryScript(bm, "filter")
	if se != nil || ae != nil {
		return false, 0, ScriptFailure(c.Idx, se, ae, true)
	}
	v, rerr := cs.Run(c, RunOpts{})
	if rerr != nil {
		return false, 0, ScriptShardError(c.Idx, rerr)
	}
	if b, _ := v.(bool); b {
		return true, boost, nil
	}
	return false, 0, nil
}

// luceneDocNum is the position of a document in its index, which stands in
// for the Lucene doc id in error messages.
func luceneDocNum(idx *model.Index, id string) int {
	for i, d := range idx.Order {
		if d == id {
			return i
		}
	}
	return 0
}

type scriptScoreKey struct {
	index *model.Index
	body  unsafe.Pointer
}

type preparedScriptScore struct {
	bm            map[string]any
	inner         map[string]any
	innerMatchAll bool
	innerBoost    float64
	hasScript     bool
	isKnn         bool
	knnSpec       map[string]any
	script        *CompiledScript
	boost         float64
	hasBoost      bool
	minScore      float64
	hasMinScore   bool
}

func (p *QueryPlan) scriptScore(idx *model.Index, bm map[string]any) (*preparedScriptScore, *apierr.Error) {
	if p != nil {
		key := scriptScoreKey{idx, reflect.ValueOf(bm).UnsafePointer()}
		if prepared := p.scriptScores[key]; prepared != nil {
			return prepared, nil
		}
		prepared, err := prepareScriptScore(bm)
		if err != nil {
			return nil, err
		}
		if p.scriptScores == nil {
			p.scriptScores = make(map[scriptScoreKey]*preparedScriptScore, 2)
		}
		p.scriptScores[key] = prepared
		return prepared, nil
	}
	return prepareScriptScore(bm)
}

func prepareScriptScore(bm map[string]any) (*preparedScriptScore, *apierr.Error) {
	inner, ok := bm["query"].(map[string]any)
	if !ok {
		return nil, apierr.Parsing("[script_score] requires 'query'")
	}
	innerMatchAll, innerBoost := parseSimpleMatchAll(inner)
	p := &preparedScriptScore{
		bm:            bm,
		inner:         inner,
		innerMatchAll: innerMatchAll,
		innerBoost:    innerBoost,
		hasScript:     bm["script"] != nil,
	}
	if sm, ok := bm["script"].(map[string]any); ok && sm["lang"] == "knn" {
		p.isKnn = true
		p.knnSpec = sm
	}
	if b, ok := jsonv.ToFloat(bm["boost"]); ok {
		p.boost = b
		p.hasBoost = true
	}
	if ms, ok := jsonv.ToFloat(bm["min_score"]); ok {
		p.minScore = ms
		p.hasMinScore = true
	}
	return p, nil
}

func (ps *preparedScriptScore) eval(c *QueryCtx) (bool, float64, *apierr.Error) {
	var base float64
	if ps.innerMatchAll {
		base = ps.innerBoost
	} else {
		matched, score, err := c.Eval(ps.inner)
		if err != nil || !matched {
			return false, 0, err
		}
		base = score
	}
	if !ps.hasScript {
		return true, base, nil
	}
	if ps.isKnn {
		score, kerr := c.knnScriptScore(ps.knnSpec)
		if kerr != nil {
			return false, 0, kerr
		}
		return knnScriptScoreFinish(ps.bm, score)
	}
	cs := ps.script
	if cs == nil {
		var se *ScriptError
		var ae *apierr.Error
		cs, se, ae = c.prepareQueryScript(ps.bm, "score")
		if se != nil || ae != nil {
			return false, 0, ScriptFailure(c.Idx, se, ae, true)
		}
		ps.script = cs
	}
	score, rerr := cs.RunScoreFloat(c, float64(float32(base)))
	if rerr != nil {
		return false, 0, ScriptShardError(c.Idx, rerr)
	}
	if score < 0 || math.IsNaN(score) {
		return false, 0, ShardError(c.Idx, apierr.BadRequest("script_score script returned an invalid score ["+
			painless.FormatDouble(score)+"] for doc ["+itoa(luceneDocNum(c.Idx, c.ID))+"]. Must be a non-negative score!"))
	}
	score = float64(float32(score))
	if ps.hasBoost {
		score = float64(float32(score * ps.boost))
	}
	if ps.hasMinScore && score < ps.minScore {
		return false, 0, nil
	}
	return true, score, nil
}

func (c *QueryCtx) evalScriptScore(body any) (bool, float64, *apierr.Error) {
	bm, ok := body.(map[string]any)
	if !ok {
		return false, 0, apierr.Parsing("[script_score] query malformed")
	}
	ps, perr := c.plan.scriptScore(c.Idx, bm)
	if perr != nil {
		return false, 0, perr
	}
	return ps.eval(c)
}
