package search

import (
	"strings"

	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/model"
	"slopensearch/internal/painless"
)

type preparedScriptField struct {
	name   string
	ignore bool
	cs     *CompiledScript
}

// PreparedScriptFields holds precompiled script_fields for a search request.
type PreparedScriptFields struct {
	fields      []preparedScriptField
	needsSource bool
}

// PrepareScriptFields compiles all script_fields once for reuse across hits.
func PrepareScriptFields(idx *model.Index, specs map[string]any) (*PreparedScriptFields, *apierr.Error) {
	names := jsonv.SortedKeys(specs)
	psf := &PreparedScriptFields{
		fields: make([]preparedScriptField, 0, len(names)),
	}
	for _, name := range names {
		spec, _ := specs[name].(map[string]any)
		ignore, _ := spec["ignore_failure"].(bool)
		cs, se, ae := PrepareScript(spec["script"], "field")
		if se != nil || ae != nil {
			return nil, ScriptFailure(idx, se, ae, false)
		}
		if cs.Ex == nil {
			src := cs.spec.Src
			if strings.Contains(src, "_source") || (strings.Contains(src, "params") && cs.scoreParams == nil) {
				psf.needsSource = true
			}
		}
		psf.fields = append(psf.fields, preparedScriptField{
			name:   name,
			ignore: ignore,
			cs:     cs,
		})
	}
	return psf, nil
}

// Eval evaluates the precompiled script_fields for a single hit.
func (psf *PreparedScriptFields) Eval(plan *QueryPlan, hit MultiHit) (map[string]any, *apierr.Error) {
	out := make(map[string]any, len(psf.fields))
	var qc *QueryCtx
	if plan != nil {
		qc = plan.ForDoc(hit.Idx, hit.Id, hit.Doc)
	} else {
		qc = NewQueryCtxForDoc(hit.Idx, hit.Id, hit.Doc)
	}
	var source *painless.Map
	if psf.needsSource {
		srcDoc := hit.SourceDoc()
		src := make(map[string]any, len(srcDoc))
		for k, v := range srcDoc {
			if k != "_ignored" {
				src[k] = v
			}
		}
		source = painless.FromJSON(jsonv.DeepCopy(src), painless.Linked).(*painless.Map)
	}
	for _, f := range psf.fields {
		v, rerr := f.cs.Run(qc, RunOpts{Source: source})
		if rerr != nil {
			if f.ignore {
				continue
			}
			return nil, ScriptShardError(hit.Idx, rerr)
		}
		if vals, ok := fieldScriptValues(v); ok {
			out[f.name] = JavaDoubles(vals)
		}
	}
	return out, nil
}

// EvalScriptFields evaluates the script_fields section of a search body.
// All script fields of a hit share one params._source map, so a script that
// mutates it is seen by the next one.
func EvalScriptFields(hit MultiHit, specs map[string]any) (map[string]any, *apierr.Error) {
	psf, err := PrepareScriptFields(hit.Idx, specs)
	if err != nil {
		return nil, err
	}
	return psf.Eval(nil, hit)
}
