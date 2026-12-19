package search

import (
	"strings"

	"slopensearch/internal/apierr"
	"slopensearch/internal/expressions"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/model"
	"slopensearch/internal/ojson"
	"slopensearch/internal/painless"
)

// ScriptSpec is a parsed "script" object.
type ScriptSpec struct {
	Src    string
	Lang   string
	Id     string // stored script id, if referenced by id
	Params map[string]any
}

// ErrName is the "script" value reported in script exceptions.
func (s *ScriptSpec) ErrName() string {
	if s.Id != "" {
		return s.Id
	}
	return s.Src
}

// ParseScriptSpec reads a script given as a string or an object and
// resolves stored scripts.
func ParseScriptSpec(raw any) (*ScriptSpec, *apierr.Error) {
	switch t := raw.(type) {
	case string:
		return &ScriptSpec{Src: t, Lang: "painless", Params: map[string]any{}}, nil
	case map[string]any:
		spec := &ScriptSpec{Lang: "painless", Params: map[string]any{}}
		if p, ok := t["params"].(map[string]any); ok {
			spec.Params = p
		}
		src, hasSrc := t["source"]
		if !hasSrc {
			src, hasSrc = t["inline"]
		}
		id, hasID := t["id"].(string)
		if hasSrc && hasID {
			return nil, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
				Reason:   "[script] failed to parse field [source]",
				CausedBy: &apierr.Error{Type: "illegal_argument_exception", Reason: "must only use one of [source, id] when specifying a script"}}
		}
		lang, hasLang := t["lang"].(string)
		if hasID {
			if hasLang {
				return nil, apierr.BadRequest("illegally specified <lang> for a stored script")
			}
			spec.Id = id
			sc, err := StoredScript(id)
			if err != nil {
				return nil, err
			}
			spec.Src, _ = sc["source"].(string)
			if l, ok := sc["lang"].(string); ok {
				spec.Lang = l
			}
			return spec, nil
		}
		if s, ok := src.(string); ok {
			spec.Src = s
		}
		if hasLang {
			spec.Lang = lang
		}
		return spec, nil
	}
	return nil, apierr.Parsing("unexpected token, expected a script")
}

func StoredScript(id string) (map[string]any, *apierr.Error) {
	if Cluster == nil {
		return nil, &apierr.Error{Type: "resource_not_found_exception", Status: 404, Reason: "unable to find script [" + id + "] in cluster state"}
	}
	sc, ok := Cluster.StoredScript(id)
	if !ok {
		return nil, &apierr.Error{Type: "resource_not_found_exception", Status: 404,
			Reason: "unable to find script [" + id + "] in cluster state"}
	}
	return sc, nil
}

var expressionContexts = map[string]bool{
	"aggregation_selector": true, "aggs": true, "bucket_aggregation": true, "field": true,
	"filter": true, "number_sort": true, "score": true, "terms_set": true,
}

// CheckScriptLang rejects languages that cannot run in a context.
func CheckScriptLang(spec *ScriptSpec, ctxName string) *apierr.Error {
	switch spec.Lang {
	case "painless":
		return nil
	case "expression":
		if !expressionContexts[ctxName] {
			return apierr.BadRequest("expression engine does not know how to handle script context [" + ctxName + "]")
		}
		return nil
	case "mustache":
		return apierr.BadRequest("mustache engine does not know how to handle context [" + ctxName + "]")
	}
	return apierr.BadRequest("script_lang not supported [" + spec.Lang + "]")
}

// CompilePainless compiles a painless spec for a context.
func CompilePainless(spec *ScriptSpec, ctxName string) (*Script, *ScriptError) {
	return CompileScript(spec.Src, ctxName, spec.ErrName())
}

// ScriptParams converts request params into a painless params map.
func ScriptParams(p map[string]any) *painless.Map {
	if p == nil {
		return painless.NewMap(painless.Hash)
	}
	return painless.FromJSON(p, painless.Hash).(*painless.Map)
}

// ShardFailure is a pre-rendered search_phase_execution_exception.
type ShardFailure struct {
	Raw    ojson.Object // complete response body, when set
	Status int
	Index  string
	Root   ojson.Object
	Shard  ojson.Object
	Top    ojson.Object
	phase  string
}

// StatusCode and ResponseBody implement apierr.Response.
func (f *ShardFailure) StatusCode() int { return f.Status }

func (f *ShardFailure) ResponseBody() any { return f.body() }

func (f *ShardFailure) body() ojson.Object {
	if f.Raw != nil {
		return f.Raw
	}
	phase := f.phase
	if phase == "" {
		phase = "query"
	}
	errObj := ojson.Object{
		{"root_cause", []any{f.Root}},
		{"type", "search_phase_execution_exception"},
		{"reason", "all shards failed"},
		{"phase", phase},
		{"grouped", true},
		{"failed_shards", []any{ojson.Object{
			{"shard", 0},
			{"index", f.Index},
			{"node", model.NodeID},
			{"reason", f.Shard},
		}}},
		{"caused_by", f.Top},
	}
	return ojson.Object{{"error", errObj}, {"status", f.Status}}
}

// ScriptShardError wraps a script exception raised while executing a query
// phase script.
func ScriptShardError(idx *model.Index, se *ScriptError) *apierr.Error {
	f := &ShardFailure{Status: 400, Index: idx.Name, Root: se.Object(false), Shard: se.Object(true), Top: se.Object(true)}
	return &apierr.Error{Type: "script_exception", Status: 400, Reason: "script error", Shard: f}
}

// scriptQueryCompileError wraps a compile error of a query script, which
// fails while the shard creates the query.
func scriptQueryCompileError(idx *model.Index, se *ScriptError) *apierr.Error {
	if !se.Compile {
		return ScriptShardError(idx, se)
	}
	shard := ojson.Object{{"type", "query_shard_exception"}, {"reason", "failed to create query: compile error"},
		{"index", idx.Name}, {"index_uuid", idx.UUID}, {"caused_by", se.Object(true)}}
	f := &ShardFailure{Status: 400, Index: idx.Name, Root: se.Object(false), Shard: shard, Top: se.Object(true)}
	return &apierr.Error{Type: "script_exception", Status: 400, Reason: "script error", Shard: f}
}

// IndexFailure is the exception an index's shards failed with.
type IndexFailure struct {
	Index *model.Index
	Cause *apierr.Error
}

// IndexFailuresError is the error of a search whose shards failed on the
// indices in failed, one failure each: "all shards failed" when that is every
// index searched, wrapping the first cause, or "Partial shards failure" (with
// allow_partial_search_results=false).
func IndexFailuresError(indices []*model.Index, failed []IndexFailure, phase string) *apierr.Error {
	all := len(failed) == len(indices)
	reason := "Partial shards failure"
	if all {
		reason = "all shards failed"
	}
	roots := make([]any, 0, len(failed))
	perShard := make([]any, 0, len(failed))
	var top ojson.Object
	for i, f := range failed {
		root, shard, t := shardExceptionObjects(f.Index, f.Cause)
		roots = append(roots, root)
		perShard = append(perShard, IndexFailureObject(f))
		if i == 0 {
			top = shard
			if all {
				top = t
			}
		}
	}
	body := ojson.Object{{"error", ojson.Object{
		{"root_cause", roots},
		{"type", "search_phase_execution_exception"},
		{"reason", reason},
		{"phase", phase},
		{"grouped", true},
		{"failed_shards", perShard},
		{"caused_by", top},
	}}, {"status", 400}}
	return &apierr.Error{Type: "search_phase_execution_exception", Status: 400, Reason: reason,
		Shard: &ShardFailure{Raw: body, Status: 400}}
}

// IndexFailureObject is an index's failure as _shards.failures and
// failed_shards list it.
func IndexFailureObject(f IndexFailure) ojson.Object {
	_, shard, _ := shardExceptionObjects(f.Index, f.Cause)
	return ojson.Object{{"shard", 0}, {"index", f.Index.Name}, {"node", model.NodeID}, {"reason", shard}}
}

// ShardError reports a non-script exception raised on the shard.
func ShardError(idx *model.Index, e *apierr.Error) *apierr.Error {
	if e.Shard != nil {
		return e
	}
	status := e.Status
	if status == 0 {
		status = 400
	}
	root, shard, top := shardExceptionObjects(idx, e)
	if status == 404 {
		top = shard
	}
	f := &ShardFailure{Status: status, Index: idx.Name, Root: root, Shard: shard, Top: top}
	return &apierr.Error{Type: e.Type, Status: status, Reason: e.Reason, Shard: f}
}

// shardExceptionObjects renders an exception a shard failed with: as the
// root cause, as the shard's failure reason, and as the search's caused_by.
// A query_shard_exception names its index and is the cause itself; any other
// exception reaches caused_by wrapped in one of its own type.
func shardExceptionObjects(idx *model.Index, e *apierr.Error) (root, shard, top ojson.Object) {
	obj := ojson.Object{{"type", e.Type}, {"reason", e.Reason}}
	if e.Type == "query_shard_exception" {
		obj = append(obj, ojson.KV{"index", idx.Name}, ojson.KV{"index_uuid", idx.UUID})
		return obj, obj, obj
	}
	return obj, obj, ojson.Object{{"type", e.Type}, {"reason", e.Reason}, {"caused_by", obj}}
}

// ScriptFailure turns any script setup or execution error into a shard
// failure.
func ScriptFailure(idx *model.Index, se *ScriptError, ae *apierr.Error, query bool) *apierr.Error {
	if se != nil {
		if query {
			return scriptQueryCompileError(idx, se)
		}
		return ScriptShardError(idx, se)
	}
	if ae == nil {
		return nil
	}
	if ae.Type == "x_content_parse_exception" || (ae.Type == "illegal_argument_exception" && ae.Reason == "illegally specified <lang> for a stored script") {
		return ae
	}
	return ShardError(idx, ae)
}

// CompiledScript is a script prepared for one context, in either language.
type CompiledScript struct {
	spec            *ScriptSpec
	ctx             string
	pl              *Script
	Ex              *expressions.Script
	linked          map[*model.Index]*expressions.Linked
	usesRandomScore bool
	scoreParams     *painless.Map
}

// PrepareScript parses, resolves and compiles a script for a context.
func PrepareScript(raw any, ctxName string) (*CompiledScript, *ScriptError, *apierr.Error) {
	spec, ae := ParseScriptSpec(raw)
	if ae != nil {
		return nil, nil, ae
	}
	return prepareSpec(spec, ctxName)
}

func prepareSpec(spec *ScriptSpec, ctxName string) (*CompiledScript, *ScriptError, *apierr.Error) {
	cs := &CompiledScript{spec: spec, ctx: ctxName}
	switch spec.Lang {
	case "expression":
		ex, se, ae := PrepareExpression(spec.Src, ctxName)
		if se != nil || ae != nil {
			if se != nil {
				se.Script = spec.ErrName()
			}
			return nil, se, ae
		}
		cs.Ex = ex
		cs.linked = map[*model.Index]*expressions.Linked{}
		return cs, nil, nil
	}
	if ae := CheckScriptLang(spec, ctxName); ae != nil {
		return nil, nil, ae
	}
	pl, se := CompilePainless(spec, ctxName)
	if se != nil {
		return nil, se, nil
	}
	cs.pl = pl
	if pl.s.HasScoreExpression() {
		cs.scoreParams = ScriptParams(spec.Params)
	}
	cs.usesRandomScore = strings.Contains(spec.Src, "randomScore")
	return cs, nil, nil
}

// RunOpts carries the per-execution bindings of a script.
type RunOpts struct {
	Score    float64
	Value    any
	Source   *painless.Map  // params._source
	Vars     map[string]any // extra context variables (ctx, state, states, ...)
	Params   map[string]any // extra params (bucket paths, num_terms, ...)
	PlParams *painless.Map  // reuse this params map (shared state)
}

// link binds an expression to an index (cached).
func (cs *CompiledScript) link(idx *model.Index, extra map[string]any) (*expressions.Linked, *ScriptError) {
	if l, ok := cs.linked[idx]; ok && extra == nil {
		return l, nil
	}
	params := map[string]any{}
	for k, v := range cs.spec.Params {
		params[k] = v
	}
	for k, v := range extra {
		params[k] = v
	}
	needsScore := cs.ctx == "score" || cs.ctx == "number_sort" || cs.ctx == "aggs"
	l, err := expressions.Link(cs.Ex, expressions.Env{Fields: exprFields(idx), Params: params, ToFloat: jsonv.ToFloat,
		AllowValue: cs.ctx == "aggs", AllowScore: needsScore})
	if err != nil {
		se := expressionScriptErr(err, cs.spec.Src)
		se.Script = cs.spec.ErrName()
		return nil, se
	}
	if extra == nil {
		cs.linked[idx] = l
	}
	return l, nil
}

// Run executes the script for one document (qc may be nil for scripts
// without document access).
func (cs *CompiledScript) Run(qc *QueryCtx, o RunOpts) (any, *ScriptError) {
	if cs.Ex != nil {
		var idx *model.Index
		if qc != nil {
			idx = qc.Idx
		}
		var extra map[string]any
		if len(o.Params) > 0 {
			extra = o.Params
		}
		l, se := cs.link(idx, extra)
		if se != nil {
			return nil, se
		}
		v := l.Eval(exprDoc{qc}, o.Score, o.Value)
		switch cs.ctx {
		case "filter", "aggregation_selector":
			return v != 0, nil
		}
		return v, nil
	}
	if cs.scoreParams != nil && qc != nil && len(o.Vars) == 0 && len(o.Params) == 0 && o.Source == nil && o.PlParams == nil {
		value, err := cs.pl.s.RunScoreExpression(DocLookup(qc), cs.scoreParams, o.Score)
		return cs.pl.result(value, err, cs.spec.ErrName())
	}
	params := o.PlParams
	if params == nil {
		params = ScriptParams(cs.spec.Params)
	}
	for k, v := range o.Params {
		params.Put(k, painless.FromJSON(v, painless.Hash))
	}
	if o.Source != nil {
		params.Put("_source", o.Source)
	}
	b := painless.Bindings{Vars: map[string]any{"params": params, "_score": o.Score, "_value": painless.FromJSON(o.Value, painless.Hash)}}
	for k, v := range o.Vars {
		b.Vars[k] = v
	}
	if qc != nil {
		b.Vars["doc"] = DocLookup(qc)
		if cs.ctx == "score" {
			b.Funcs = scoreBuiltins
			if cs.usesRandomScore {
				b.Funcs = ScoreBindings(qc)
			}
		}
	}
	return cs.pl.Exec(b, cs.spec.ErrName())
}

// RunScoreFloat evaluates a score script and returns its float64 score directly,
// using the zero-allocation unboxed score expression path when supported.
func (cs *CompiledScript) RunScoreFloat(qc *QueryCtx, score float64) (float64, *ScriptError) {
	if cs.pl != nil && cs.scoreParams != nil && qc != nil && cs.pl.s.HasScoreFloat() {
		v, err := cs.pl.s.RunScoreFloat(DocLookup(qc), cs.scoreParams, score)
		if err != nil {
			name := cs.spec.ErrName()
			if name == "" {
				name = cs.pl.s.Source()
			}
			return 0, plRuntimeFailure(cs.pl, name, err)
		}
		return v, nil
	}
	v, se := cs.Run(qc, RunOpts{Score: score})
	if se != nil {
		return 0, se
	}
	return painless.F64(v), nil
}
