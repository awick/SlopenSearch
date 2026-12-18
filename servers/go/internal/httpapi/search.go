package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"slopensearch/internal/aggs"
	"slopensearch/internal/apierr"
	"slopensearch/internal/cluster"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/ojson"
	"slopensearch/internal/painless"
	"slopensearch/internal/search"
	"slopensearch/internal/settings"
	"slopensearch/internal/suggest"
)

type fieldSpec struct {
	name   string
	format string
}

func parseFieldSpecs(raw any) []fieldSpec {
	var out []fieldSpec
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	for _, e := range list {
		switch t := e.(type) {
		case string:
			out = append(out, fieldSpec{name: t})
		case map[string]any:
			name, _ := jsonv.ToString(t["field"])
			if name == "" {
				continue
			}
			format, _ := jsonv.ToString(t["format"])
			out = append(out, fieldSpec{name: name, format: format})
		}
	}
	return out
}

// docValuesOutput returns the values to render for docvalue_fields / fields.
func docValuesOutput(idx *model.Index, id, field string, spec fieldSpec, fallbackSource bool) ([]any, bool, *apierr.Error) {
	field = mapping.ResolveAliasField(idx, field)
	if i := strings.Index(field, "#"); i > 0 {
		base := field[:i]
		if bdef, ok := mapping.FieldDef(idx, base); ok {
			if bt, _ := bdef["type"].(string); bt == "join" {
				docSrc, _ := idx.DocSource(id)
				name, parent := search.JoinParts(docSrc[base])
				relations, _ := bdef["relations"].(map[string]any)
				if name != "" && parent != "" && search.JoinParentRelation(relations, name) == field[i+1:] {
					return []any{parent}, true, nil
				}
				return nil, false, nil
			}
		}
	}
	def, hasDef := mapping.FieldDef(idx, field)
	if !hasDef {
		return nil, false, nil
	}
	if t, _ := def["type"].(string); t == "knn_vector" {
		return search.KnnFieldOutput(idx, id, field, def, fallbackSource)
	}
	ftype := ""
	hasDV := true
	if hasDef {
		ftype, _ = def["type"].(string)
		if dv, ok := def["doc_values"].(bool); ok && !dv {
			hasDV = false
		}
		if ftype == "binary" {
			if dv, ok := def["doc_values"].(bool); !ok || !dv {
				hasDV = false
			}
		}
	}
	if spec.format != "" && spec.format != "use_field_mapping" {
		switch ftype {
		case "integer", "long", "short", "byte", "unsigned_long":
			reason := "Field [" + field + "] of type [" + ftype + "] doesn't support formats."
			return nil, false, &apierr.Error{Type: "search_phase_execution_exception", Status: 400, Reason: "all shards failed",
				RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason},
				CausedBy:  &apierr.Error{Type: "illegal_argument_exception", Reason: reason}}
		}
	}
	var vals []any
	var dvBuf [1]any
	if dv := idx.DocValues[id]; !dv.IsNil() {
		vals, _ = dv.GetInto(field, &dvBuf)
	}
	if ftype == "join" {
		out := []any{}
		for _, v := range vals {
			switch t := v.(type) {
			case map[string]any:
				if n, _ := t["name"].(string); n != "" {
					out = append(out, n)
				}
			case string:
				out = append(out, t)
			}
		}
		if len(out) == 0 {
			return nil, false, nil
		}
		return out, true, nil
	}
	formatted := func(list []any) []any {
		out := make([]any, 0, len(list))
		for _, v := range list {
			out = append(out, search.FormatDocValue(idx, field, ftype, v, spec.format))
		}
		return out
	}
	if search.TextLikeTypes[ftype] || !hasDV {
		if !fallbackSource {
			if search.TextLikeTypes[ftype] {
				reason := "Text fields are not optimised for operations that require per-document field data like aggregations and sorting, so these operations are disabled by default. Please use a keyword field instead. Alternatively, set fielddata=true on [" + field + "] in order to load field data by uninverting the inverted index. Note that this can use significant memory."
				return nil, false, &apierr.Error{Type: "search_phase_execution_exception", Status: 400, Reason: "all shards failed",
					RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason},
					CausedBy:  &apierr.Error{Type: "illegal_argument_exception", Reason: reason}}
			}
			if !hasDV && (len(vals) > 0 || ftype == "binary") {
				reason := "Can't load fielddata on [" + field + "] because fielddata is unsupported on fields of type [" + ftype + "]. Use doc values instead."
				return nil, false, &apierr.Error{Type: "search_phase_execution_exception", Status: 400, Reason: "all shards failed",
					RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason},
					CausedBy:  &apierr.Error{Type: "illegal_argument_exception", Reason: reason}}
			}
			return nil, false, nil
		}
		// fall back to _source values
		docSrc, _ := idx.DocSource(id)
		if v, ok := mapping.FieldValue(docSrc, field); ok {
			list := flattenAny(v)
			return formatted(list), true, nil
		}
		return nil, false, nil
	}
	if len(vals) == 0 {
		return nil, false, nil
	}
	res := formatted(vals)
	if spec.format == "" || spec.format == "use_field_mapping" {
		docSrc, _ := idx.DocSource(id)
		res = search.JavaFieldValues(docSrc, field, ftype, res, fallbackSource)
	}
	if ftype == "geo_point" && spec.format == "" {
		for i, v := range res {
			var lat, lon float64
			var ok bool
			switch gp := v.(type) {
			case model.GeoPoint:
				lat, lon, ok = gp.Lat, gp.Lon, true
			case map[string]any:
				lat, _ = jsonv.ToFloat(gp["lat"])
				lon, _ = jsonv.ToFloat(gp["lon"])
				ok = true
			}
			if ok {
				if fallbackSource {
					res[i] = map[string]any{"type": "Point", "coordinates": []any{lon, lat}}
				} else {
					res[i] = painless.FormatDouble(lat) + ", " + painless.FormatDouble(lon)
				}
			}
		}
	}
	return res, true, nil
}

func flattenAny(v any) []any {
	switch t := v.(type) {
	case []any:
		out := []any{}
		for _, e := range t {
			out = append(out, flattenAny(e)...)
		}
		return out
	case nil:
		return nil
	default:
		return []any{v}
	}
}

var searchBodyKeys = map[string]bool{
	"query": true, "post_filter": true, "sort": true, "from": true, "size": true,
	"_source": true, "aggs": true, "aggregations": true, "highlight": true,
	"track_scores": true, "docvalue_fields": true, "fields": true,
	"script_fields": true, "suggest": true, "search_pipeline": true,
	"timeout": true, "terminate_after": true, "min_score": true, "profile": true,
	"explain": true, "version": true, "seq_no_primary_term": true,
	"stored_fields": true, "collapse": true, "slice": true, "pit": true,
	"search_after": true, "runtime_mappings": true, "indices_boost": true,
	"stats": true, "track_total_hits": true, "rescore": true, "ext": true,
	"derived": true,
	"scroll":  true, "allow_no_indices": true, "allow_partial_search_results": true,
	"ignore_unavailable": true, "expand_wildcards": true, "batched_reduce_size": true,
	"ccs_minimize_roundtrips": true, "max_concurrent_shard_requests": true,
	"pre_filter_shard_size": true, "request_cache": true, "routing": true,
	"preference": true, "search_type": true, "typed_keys": true,
	"rest_total_hits_as_int": true, "source": true, "seq_no_primary_term ": true,
}

func validateSearchBody(body map[string]any) *apierr.Error {
	for k, v := range body {
		if !searchBodyKeys[k] {
			return &apierr.Error{Type: "parsing_exception", Status: 400,
				Reason: "Unknown key for a " + search.TokenType(v) + " in [" + k + "]."}
		}
	}
	if sg, ok := body["suggest"]; ok {
		if err := suggest.ValidateBody(sg); err != nil {
			return err
		}
	}
	if q, ok := body["query"]; ok {
		if q == nil {
			return &apierr.Error{Type: "parsing_exception", Status: 400,
				Reason: "Unknown key for a VALUE_NULL in [query]."}
		}
		if qm, ok := q.(map[string]any); ok && len(qm) == 0 {
			return &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: "query malformed, empty clause found at [1:9]"}
		}
	}
	return nil
}

var searchURLParams = map[string]bool{
	"q": true, "df": true, "analyzer": true, "analyze_wildcard": true,
	"default_operator": true, "lenient": true, "quote_analyzer": true,
	"quote_field_suffix": true, "fuzzy_transpositions": true,
	"fuzzy_max_expansions": true, "fuzzy_prefix_length": true, "rewrite": true,
	"minimum_should_match": true, "boost": true, "sort": true, "size": true,
	"from": true, "_source": true, "_source_includes": true, "_source_excludes": true,
	"source": true, "source_content_type": true, "source_includes": true, "source_excludes": true,
	"include_named_queries_score": true,
	"timeout":                     true, "terminate_after": true, "track_total_hits": true,
	"search_type": true, "routing": true, "preference": true, "request_cache": true,
	"allow_no_indices": true, "ignore_unavailable": true, "expand_wildcards": true,
	"allow_partial_search_results": true, "typed_keys": true,
	"rest_total_hits_as_int": true, "search_pipeline": true, "verbose_pipeline": true,
	"scroll": true, "version": true, "seq_no_primary_term": true, "explain": true,
	"stored_fields": true, "docvalue_fields": true, "fields": true, "stats": true,
	"batched_reduce_size": true, "max_concurrent_shard_requests": true,
	"pre_filter_shard_size": true, "ccs_minimize_roundtrips": true,
	"pretty": true, "human": true, "error_trace": true, "filter_path": true,
}

func validateSearchURLParams(r *http.Request) *apierr.Error {
	for k := range r.URL.Query() {
		if !searchURLParams[k] {
			return &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: "request [" + r.URL.Path + "] contains unrecognized parameter: [" + k + "]"}
		}
	}
	return nil
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request, name string) {
	if s.handleCCSSearch(w, r, name) {
		return
	}
	urlQuery := r.URL.Query()
	if _, has := urlQuery["source"]; has && urlQuery.Get("source_content_type") == "" {
		writeError(w, &apierr.Error{Type: "illegal_state_exception", Status: 500,
			Reason: "source and source_content_type parameters are required"})
		return
	}
	body, bodyRaw, apiErr := readJSONRaw(r)
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	access := scopedIndexAccess(r)
	pitID := ""
	var pitCtx *pitContext
	if rawPit, has := body["pit"]; has && rawPit != nil {
		pm, _ := rawPit.(map[string]any)
		pitID, _ = pm["id"].(string)
		if name != "" {
			writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
				Reason: "Validation Failed: 1: [indices] cannot be used with point in time;"})
			return
		}
		if !strings.HasPrefix(pitID, "slopensearch-pit-") {
			writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "invalid id: [" + pitID + "]"})
			return
		}
		ctx, ok := s.getPit(pitID)
		if !ok {
			reason := "No search context found for id [" + pitID + "]"
			writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 404,
				Reason: reason, RootCause: &apierr.Error{Type: "search_context_missing_exception", Reason: reason}})
			return
		}
		pitCtx = ctx
	}
	if search.SortParsedFirst(bodyRaw) {
		if serr := search.CheckSortClauses(bodyRaw); serr != nil {
			writeError(w, serr)
			return
		}
	}
	if apiErr := validateSearchBody(body); apiErr != nil {
		writeError(w, apiErr)
		return
	}
	if apiErr := validateSearchURLParams(r); apiErr != nil {
		writeError(w, apiErr)
		return
	}
	lockTarget := name
	if access != nil {
		// Query lookups can read another permitted index during evaluation.
		lockTarget = ""
	}
	defer s.lockSearchViewForTarget(lockTarget, pitCtx)()
	o := s.parseResolveParams(r, specOpts{closedError: true})
	var indices []*model.Index
	if pitCtx != nil {
		indices = []*model.Index{pitCtx.idx}
	} else {
		var apiErr2 *apierr.Error
		indices, apiErr2 = s.resolveSpec(name, o)
		if apiErr2 != nil {
			if access != nil && name != "" && !access.allowed(searchReadAction, name) {
				apiErr2 = access.denied(searchReadAction)
			}
			writeError(w, apiErr2)
			return
		}
	}
	if access != nil {
		if err := access.checkIndices(indices); err != nil {
			writeError(w, err)
			return
		}
		for _, idx := range indices {
			if err := s.checkLookups(access, searchAliasFilter(idx, name)); err != nil {
				writeError(w, err)
				return
			}
		}
	}

	pipe, pipeErr := s.resolveSearchPipeline(r, body, indices)
	if pipeErr != nil {
		writeError(w, pipeErr)
		return
	}
	var pipeState *searchPipeState
	var verboseResults []any
	verbosePipeline := queryBool(r, "verbose_pipeline")
	if pipe != nil {
		var perr *apierr.Error
		pipeState, verboseResults, perr = applySearchRequestProcessors(body, pipe, verbosePipeline)
		if perr != nil {
			writeError(w, perr)
			return
		}
	}
	if access != nil {
		if err := s.checkLookups(access, body); err != nil {
			writeError(w, err)
			return
		}
	}

	if st := urlQuery.Get("search_type"); st != "" {
		switch st {
		case "query_then_fetch", "dfs_query_then_fetch":
		case "query_and_fetch", "fetch_by_query":
			writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: "Unsupported search type [" + st + "]"})
			return
		default:
			writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: "No search type for [" + st + "]"})
			return
		}
	}
	if rc := urlQuery.Get("request_cache"); rc != "" && rc != "true" && rc != "false" {
		writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "Failed to parse value [" + rc + "] as only [true] or [false] are allowed."})
		return
	}
	for _, spec := range []struct {
		key string
		min int
		msg string
	}{
		{"batched_reduce_size", 2, "batchedReduceSize must be >= 2"},
		{"pre_filter_shard_size", 1, "preFilterShardSize must be >= 1"},
		{"max_concurrent_shard_requests", 1, "maxConcurrentShardRequests must be >= 1"},
	} {
		if v := urlQuery.Get(spec.key); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < spec.min {
				writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: spec.msg})
				return
			}
		}
	}
	for _, tv := range []string{urlQuery.Get("timeout")} {
		if tv == "" {
			continue
		}
		if !validTimeoutString(tv) {
			writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "failed to parse [" + tv + "]"})
			return
		}
	}
	if bt, ok := body["timeout"].(string); ok && bt != "" && !validTimeoutString(bt) {
		writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "failed to parse [" + bt + "]"})
		return
	}
	query, _ := body["query"].(map[string]any)
	if vals, has := urlQuery["q"]; has {
		var qerr *apierr.Error
		query, qerr = parseQParamOpts(vals[0], urlQuery.Get("df"), urlQuery.Get("default_operator"))
		if qerr != nil {
			writeError(w, qerr)
			return
		}
	}
	if query == nil {
		query = map[string]any{"match_all": map[string]any{}}
	}
	var vidx *model.Index
	if pitCtx != nil {
		vidx = pitCtx.idx
	} else if len(indices) > 0 {
		vidx = indices[0]
	}
	if vidx != nil {
		if defs, ok := body["derived"]; ok && defs != nil {
			oldDerived, hadDerived := vidx.Mappings["derived"]
			if derr := mapping.ApplyRequestDerived(vidx, defs); derr != nil {
				writeError(w, derr)
				return
			}
			defer func() {
				if hadDerived {
					vidx.Mappings["derived"] = oldDerived
				} else {
					delete(vidx.Mappings, "derived")
				}
				mapping.RecomputeAllDocValues(vidx)
				mapping.EnsureFieldTypes(vidx)
			}()
		}
		if kerr := search.CheckKnnClauses(bodyRaw); kerr != nil {
			writeError(w, kerr)
			return
		}
		if verr := search.ValidateQuery(vidx, query); verr != nil {
			if verr.Clause != "" {
				annotateQueryClause(verr, bodyRaw)
				writeError(w, verr)
			} else if verr.ForceTop {
				writeError(w, verr)
			} else {
				writeQueryShardError(w, vidx, verr)
			}
			return
		}
	}

	if body["size"] == nil {
		if _, exists := body["size"]; exists {
			writeError(w, apierr.Parsing("Unknown key for a VALUE_NULL in [size]."))
			return
		}
	}
	if body["from"] == nil {
		if _, exists := body["from"]; exists {
			writeError(w, apierr.Parsing("Unknown key for a VALUE_NULL in [from]."))
			return
		}
	}
	from := jsonv.Int(body, "from", 0)
	size := jsonv.Int(body, "size", 10)
	if v := urlQuery.Get("from"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: "Failed to parse int parameter [from] with value [" + v + "]"})
			return
		}
		from = n
	}
	if v := urlQuery.Get("size"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: "Failed to parse int parameter [size] with value [" + v + "]"})
			return
		}
		size = n
	}
	if from < 0 {
		writeError(w, apierr.BadRequest(fmt.Sprintf("[from] parameter cannot be negative, found [%d]", from)))
		return
	}
	if size < 0 {
		writeError(w, apierr.BadRequest(fmt.Sprintf("[size] parameter cannot be negative, found [%d]", size)))
		return
	}
	scrollParam := urlQuery.Get("scroll")
	restInt := urlQuery.Get("rest_total_hits_as_int") == "true"
	if scrollParam != "" {
		if verr := validateScrollParams(r, body, from, size); verr != nil {
			writeError(w, verr)
			return
		}
	}
	sliceID, sliceMax := -1, 0
	if rawSlice, ok := body["slice"].(map[string]any); ok {
		if scrollParam == "" && body["pit"] == nil {
			reason := "`slice` cannot be used outside of a scroll context or PIT context"
			writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 500,
				Reason: reason, Phase: "query",
				RootCause: &apierr.Error{Type: "search_exception", Reason: reason}})
			return
		}
		if f, ok := jsonv.ToFloat(rawSlice["id"]); ok {
			sliceID = int(f)
		}
		if f, ok := jsonv.ToFloat(rawSlice["max"]); ok {
			sliceMax = int(f)
		}
		if sliceMax <= 1 {
			writeError(w, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
				Reason:   "max must be greater than 1",
				CausedBy: &apierr.Error{Type: "illegal_argument_exception", Reason: "max must be greater than 1"}})
			return
		}
		if sliceID >= sliceMax {
			writeError(w, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
				Reason:   "max must be greater than id",
				CausedBy: &apierr.Error{Type: "illegal_argument_exception", Reason: "max must be greater than id"}})
			return
		}
	}
	for _, idx := range indices {
		window := 10000
		if v, ok := settings.Find(idx.Settings, "max_result_window"); ok {
			if n, ok := settings.ValueInt(v); ok {
				window = n
			}
		}
		if from+size > window {
			reason := fmt.Sprintf("Result window is too large, from + size must be less than or equal to: [%d] but was [%d]. See the scroll api for a more efficient way to request large data sets. This limit can be set by changing the [index.max_result_window] index level setting.", window, from+size)
			if urlQuery.Get("scroll") != "" {
				reason = fmt.Sprintf("Batch size is too large, size must be less than or equal to: [%d] but was [%d].", window, size)
			}
			writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
				Reason: reason, Phase: "query", RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason}})
			return
		}
	}

	boostMap := map[*model.Index]float64{}
	if rawBoost, ok := body["indices_boost"]; ok && rawBoost != nil {
		var entries []any
		if arr, isArr := rawBoost.([]any); isArr {
			entries = arr
		} else {
			entries = []any{rawBoost}
		}
		for _, ent := range entries {
			obj, _ := ent.(map[string]any)
			for pat, val := range obj {
				f, _ := jsonv.ToFloat(val)
				boosted, berr := s.resolveSpec(pat, o)
				if access != nil {
					if berr == nil {
						berr = access.checkIndices(boosted)
					} else if !access.allowed(searchReadAction, pat) {
						berr = access.denied(searchReadAction)
					}
				}
				if berr != nil {
					writeError(w, berr)
					return
				}
				for _, bi := range boosted {
					boostMap[bi] = f
				}
			}
		}
	}
	aggSpec, hasAggs := body["aggregations"].(map[string]any)
	if !hasAggs {
		aggSpec, hasAggs = body["aggs"].(map[string]any)
	}
	postFilter, _ := body["post_filter"].(map[string]any)
	minScore, hasMinScore := jsonv.ToFloat(body["min_score"])
	plainWindow := scrollParam == "" && sliceMax == 0 && pitCtx == nil &&
		body["sort"] == nil && urlQuery.Get("sort") == "" && body["search_after"] == nil &&
		body["rescore"] == nil && body["collapse"] == nil && body["terminate_after"] == nil &&
		urlQuery.Get("terminate_after") == ""
	collectTotal := plainWindow && size == 0 && (len(postFilter) == 0 || hasAggs)
	var matched []search.MultiHit
	var aggHits []aggs.Hit
	var aggTerms []string
	if hasAggs && len(indices) > 0 {
		aggTerms = queryHighlightTerms(body["query"])
	}
	var topScores *search.TopScores
	if plainWindow && size > 0 && !hasAggs && len(postFilter) == 0 && len(boostMap) == 0 &&
		len(indices) == 1 && indices[0].Name == name && from+size <= len(indices[0].Docs)/4 && search.CanCollectTopScores(query) {
		topScores = search.NewTopScores(from + size)
	}
	var topSort *search.TopSortCollector
	var preSortSpecs []search.SortSpec
	trackScoresPre, _ := body["track_scores"].(bool)
	if topScores == nil && !hasAggs && len(postFilter) == 0 && scrollParam == "" && sliceMax == 0 &&
		pitCtx == nil && body["collapse"] == nil && body["rescore"] == nil &&
		body["terminate_after"] == nil && urlQuery.Get("terminate_after") == "" &&
		!trackScoresPre && len(indices) == 1 && indices[0].Name == name &&
		(body["sort"] != nil || urlQuery.Get("sort") != "") &&
		from+size <= len(indices[0].Docs)/4 {
		if specs, serr := search.ParseSortSpecs(body["sort"], urlQuery.Get("sort")); serr == nil && search.CheckSortClauses(bodyRaw) == nil && search.CanStreamTopSort(specs) {
			hasScore := false
			hasShardDoc := false
			for _, sp := range specs {
				if sp.Field == "_score" {
					hasScore = true
				}
				if sp.Field == "_shard_doc" {
					hasShardDoc = true
				}
			}
			afterPre, hasAfterPre := body["search_after"].([]any)
			afterValid := !hasAfterPre || (len(afterPre) == len(specs) && from == 0)
			if afterValid && hasAfterPre {
				for i, sp := range specs {
					if def, ok := mapping.FieldDef(indices[0], sp.Field); ok {
						ft, _ := def["type"].(string)
						if mapping.IsNumericType(ft) && ft != "date" && ft != "date_nanos" {
							if _, conv := jsonv.ToFloat(afterPre[i]); !conv {
								afterValid = false
								break
							}
						}
					}
				}
			}
			if !hasScore && !hasShardDoc && afterValid && search.ValidateSortSpecs(specs, indices) == nil {
				search.PrepareNumericSortColumns(indices[0], specs, afterPre, len(indices[0].Docs))
				preSortSpecs = specs
				topSort = search.NewTopSortCollector(from+size, specs, afterPre)
			}
		}
	}
	total := 0
	collectHit := func(idx *model.Index, id string, doc map[string]any, score float64, ordinal int) {
		if hasMinScore && !(score >= minScore) {
			return
		}
		if collectTotal {
			total++
			if hasAggs {
				aggHits = append(aggHits, aggs.Hit{Idx: idx, ID: id, Doc: doc, Score: score, Terms: aggTerms, Ordinal: ordinal})
			}
			return
		}
		hit := search.MultiHit{Idx: idx, Id: id, Doc: doc, Score: score, DocOrdinal: ordinal}
		if topScores != nil {
			topScores.Add(hit)
			return
		}
		if topSort != nil {
			topSort.Add(hit)
			return
		}
		matched = append(matched, hit)
	}
	var plan search.QueryPlan
	if access != nil {
		plan.CheckQuery = func(v any) *apierr.Error { return s.checkLookups(access, v) }
	}
	shards := 0
	sf := newShardFilter(r, indices)
	snap := s.clusterSnapshot()
	pref := urlQuery.Get("preference")
	var shardChosenNode map[string]map[int]string
	wantExplain := paramBool(r, "explain")
	if v, ok := body["explain"].(bool); ok && v {
		wantExplain = true
	}
	if snap.MultiNode {
		awAttr, zeroZones := s.activeZeroWeightZones()
		if awAttr != "" && s.isWeightedRoutingStrict() {
			if strings.HasPrefix(pref, "_only_nodes:") || strings.HasPrefix(pref, "_prefer_nodes:") {
				writeError(w, &apierr.Error{
					Type:   "preference_based_search_not_allowed_exception",
					Status: 403,
					Reason: "Preference type based routing not allowed with strict weighted shard routing enabled",
				})
				return
			}
		}
		if pref != "" || wantExplain || awAttr != "" {
			applyWeights := awAttr != "" && !strings.HasPrefix(pref, "_primary") &&
				!strings.HasPrefix(pref, "_replica") &&
				pref != "_local" && pref != "_only_local" &&
				!strings.HasPrefix(pref, "_only_nodes:") &&
				!strings.HasPrefix(pref, "_prefer_nodes:")
			shardChosenNode = make(map[string]map[int]string, len(indices))
			for _, idx := range indices {
				alloc := s.indexAllocation(idx)
				m := make(map[int]string, idx.NumShards())
				for sh := 0; sh < idx.NumShards(); sh++ {
					if !sf.allowsShard(idx, sh) {
						continue
					}
					copies := alloc.Shards[sh]
					if applyWeights {
						var weighted []cluster.ShardCopy
						for _, c := range copies {
							if c.State == "STARTED" {
								if n, ok := snap.NodeByID(c.NodeID); ok && !zeroZones[n.Attrs[awAttr]] {
									weighted = append(weighted, c)
								}
							}
						}
						if len(weighted) > 0 {
							copies = weighted
						}
					}
					chosen, selErr := cluster.SelectShardCopies(snap, copies, pref)
					if selErr != nil {
						writeError(w, &apierr.Error{Type: "illegal_argument_exception", Reason: selErr.Error(), Status: 400})
						return
					}
					if len(chosen) > 0 {
						m[sh] = chosen[0].NodeID
					}
				}
				shardChosenNode[idx.Name] = m
			}
		}
	}
	missingShardCount := 0
	if snap.MultiNode {
		var missingLabels []string
		activeCount := 0
		var activeIndices []*model.Index
		for _, idx := range indices {
			alloc := s.indexAllocation(idx)
			idxActive := 0
			for sh := 0; sh < idx.NumShards(); sh++ {
				if !sf.allowsShard(idx, sh) {
					continue
				}
				hasStarted := false
				for _, c := range alloc.Shards[sh] {
					if c.State == "STARTED" {
						if pref == "_only_local" && c.NodeID != snap.Local.ID {
							continue
						}
						hasStarted = true
						break
					}
				}
				if hasStarted {
					activeCount++
					idxActive++
				} else {
					missingLabels = append(missingLabels, fmt.Sprintf("[%s][%d]", idx.Name, sh))
				}
			}
			if idxActive > 0 {
				activeIndices = append(activeIndices, idx)
			}
		}
		missingShardCount = len(missingLabels)
		if missingShardCount > 0 {
			allowPartial := !strings.EqualFold(urlQuery.Get("allow_partial_search_results"), "false")
			if !allowPartial {
				reason := fmt.Sprintf("Search rejected due to missing shards [%s]. Consider using `allow_partial_search_results` setting to bypass this error.", strings.Join(missingLabels, ", "))
				writeJSON(w, 503, map[string]any{
					"error": map[string]any{
						"root_cause":    []any{},
						"type":          "search_phase_execution_exception",
						"reason":        "all shards failed",
						"phase":         "query",
						"grouped":       true,
						"failed_shards": []any{},
						"caused_by": map[string]any{
							"type":   "search_exception",
							"reason": reason,
						},
					},
					"status": 503,
				})
				return
			}
			if activeCount == 0 {
				writeJSON(w, 503, map[string]any{
					"error": map[string]any{
						"root_cause":    []any{},
						"type":          "search_phase_execution_exception",
						"reason":        "all shards failed",
						"phase":         "query",
						"grouped":       true,
						"failed_shards": []any{},
					},
					"status": 503,
				})
				return
			}
			indices = activeIndices
			if pref == "_only_local" {
				localSF := &shardFilter{active: true, allowed: map[*model.Index]map[int]bool{}}
				for _, idx := range indices {
					alloc := s.indexAllocation(idx)
					set := map[int]bool{}
					for sh := 0; sh < idx.NumShards(); sh++ {
						if !sf.allowsShard(idx, sh) {
							continue
						}
						for _, c := range alloc.Shards[sh] {
							if c.State == "STARTED" && c.NodeID == snap.Local.ID {
								set[sh] = true
								localSF.total++
								break
							}
						}
					}
					localSF.allowed[idx] = set
				}
				sf = localSF
			}
		}
	}
	// Aggregations use only shards whose index supplies the required field data.
	aggFailedShards := 0
	var aggShardFailures []any
	if hasAggs && len(indices) > 0 {
		kept := make([]*model.Index, 0, len(indices))
		var failed []any
		failedShardCount := 0
		firstReason := ""
		for _, idx := range indices {
			reason := aggs.FielddataFailureReason(aggSpec, idx, len(indices) > 1)
			if reason == "" {
				kept = append(kept, idx)
				continue
			}
			if firstReason == "" {
				firstReason = reason
			}
			failedShardCount += idx.NumShards()
			failed = append(failed, ojson.Object{
				{"shard", 0}, {"index", idx.Name}, {"node", model.NodeID},
				{"reason", ojson.Object{{"type", "illegal_argument_exception"}, {"reason", reason}}},
			})
		}
		if len(failed) > 0 {
			allowPartial := body["allow_partial_search_results"] != false
			if urlQuery.Has("allow_partial_search_results") {
				allowPartial = urlQuery.Get("allow_partial_search_results") != "false"
			}
			if len(kept) == 0 || !allowPartial {
				cause := &apierr.Error{Type: "illegal_argument_exception", Reason: firstReason}
				writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
					Reason: "all shards failed", Phase: "query", RootCause: cause, CausedBy: cause})
				return
			}
			indices = kept
			aggFailedShards, aggShardFailures = failedShardCount, failed
		}
	}
	typedAggs := urlQuery.Get("typed_keys") != "" && urlQuery.Get("typed_keys") != "false"
	var directAggOut map[string]any
	directTotal := false
	allDocsDirectAggs := collectTotal && hasAggs && !hasMinScore && len(postFilter) == 0 &&
		len(indices) == 1 && indices[0].Name == name && sf == nil &&
		len(query) == 1 && query["match_all"] != nil &&
		len(indices[0].Pending) == 0 && len(indices[0].Docs) == len(indices[0].Order) &&
		aggs.CanEvaluateAllDocs(aggSpec, indices[0], typedAggs)
	if !allDocsDirectAggs && collectTotal && hasAggs && !hasMinScore && len(indices) == 1 && indices[0].Name == name &&
		sf == nil && len(query) == 1 && query["match_all"] != nil {
		aggHits = make([]aggs.Hit, 0, len(indices[0].Docs))
	}
	dfsSearch := urlQuery.Get("search_type") == "dfs_query_then_fetch"
	matchAllPage := plainWindow && sf == nil && len(indices) == 1 && indices[0].Name == name &&
		!hasAggs && !hasMinScore && len(postFilter) == 0 && len(query) == 1 && query["match_all"] != nil
	matchAllScore := 0.0
	ctx := r.Context()
	if allDocsDirectAggs {
		idx := indices[0]
		if err := readBlockError(idx); err != nil {
			writeError(w, err)
			return
		}
		if _, _, maErr := plan.ForDoc(idx, "", nil).Eval(query); maErr != nil {
			if isQueryShardCause(maErr) {
				writeQueryShardError(w, idx, maErr)
			} else {
				writeError(w, maErr)
			}
			return
		}
		shards = idx.NumShards()
		total = len(idx.Order)
	} else if matchAllPage {
		idx := indices[0]
		if err := readBlockError(idx); err != nil {
			writeError(w, err)
			return
		}
		shards = idx.NumShards()
		total = len(idx.Docs)
		for id := range idx.Pending {
			if _, live := idx.Docs[id]; live {
				total--
			}
		}
		_, matchAllScore, _ = plan.ForDoc(idx, "", nil).Eval(query)
		if boost, ok := boostMap[idx]; ok {
			matchAllScore *= boost
		}
		if size > 0 && from < total {
			matched = make([]search.MultiHit, 0, min(size, total-from))
			for pos, id := range idx.Order {
				if pos&255 == 0 && ctx.Err() != nil {
					return
				}
				doc, live := idx.Docs[id]
				_, pending := idx.Pending[id]
				if !live || pending {
					continue
				}
				if from > 0 {
					from--
					continue
				}
				matched = append(matched, search.MultiHit{Idx: idx, Id: id, Doc: doc, Score: matchAllScore, DocOrdinal: pos + 1})
				if len(matched) == size {
					break
				}
			}
		}
		from = 0
	} else if pitCtx != nil {
		shards = pitCtx.shards
		for i, h := range pitCtx.hits {
			if i&255 == 0 && ctx.Err() != nil {
				return
			}
			qc := plan.ForDoc(h.Idx, h.Id, h.Doc)
			ok, score, err := qc.Eval(query)
			if err != nil {
				if isQueryShardCause(err) {
					writeQueryShardError(w, h.Idx, err)
				} else {
					writeError(w, err)
				}
				return
			}
			if ok {
				if f, has := boostMap[h.Idx]; has {
					score *= f
				}
				collectHit(h.Idx, h.Id, h.Doc, score, 0)
			}
		}
	} else {
		for _, idx := range indices {
			if err := readBlockError(idx); err != nil {
				writeError(w, err)
				return
			}
			q := query
			if f := searchAliasFilter(idx, name); f != nil {
				q = map[string]any{"bool": map[string]any{"must": []any{query, f}}}
			}
			if sf != nil {
				shards += len(sf.allowed[idx])
			} else {
				shards += idx.NumShards()
			}
			shardScore := prepareShardScore(idx, q, dfsSearch)
			if sf == nil {
				plan.PrepareFieldScoreColumn(idx, q)
			}
			simpleMatchAll := len(q) == 1 && q["match_all"] != nil
			baseMatchAllScore := 0.0
			if simpleMatchAll {
				var maErr *apierr.Error
				_, baseMatchAllScore, maErr = plan.ForDoc(idx, "", nil).Eval(q)
				if maErr != nil {
					if isQueryShardCause(maErr) {
						writeQueryShardError(w, idx, maErr)
					} else {
						writeError(w, maErr)
					}
					return
				}
			}
			hasPending := len(idx.Pending) > 0
			idxBoost, hasIdxBoost := boostMap[idx]
			if exactOrds, exactScore, isExact := search.ExactKeywordPostings(idx, q); isExact {
				score := exactScore
				if hasIdxBoost {
					score *= idxBoost
				}
				if hasMinScore && !(score >= minScore) && shardScore == nil {
					continue
				}
				order := idx.Order
				if topScores != nil && sf == nil && shardScore == nil {
					allLive := !hasPending && len(idx.Docs) == len(order)
					for i, ord := range exactOrds {
						if !topScores.Accepts(score) {
							if allLive {
								topScores.Skip(len(exactOrds) - i)
								break
							}
							id := order[ord]
							if _, live := idx.Docs[id]; live {
								if !hasPending {
									topScores.Skip(1)
								} else if _, pending := idx.Pending[id]; !pending {
									topScores.Skip(1)
								}
							}
							continue
						}
						id := order[ord]
						doc, live := idx.Docs[id]
						if !live {
							continue
						}
						if hasPending {
							if _, pending := idx.Pending[id]; pending {
								continue
							}
						}
						topScores.Add(search.MultiHit{Idx: idx, Id: id, Doc: doc, Score: score, DocOrdinal: int(ord) + 1})
					}
					continue
				}
				for i, ord := range exactOrds {
					if i&255 == 0 && ctx.Err() != nil {
						return
					}
					id := order[ord]
					if !sf.allows(idx, id) {
						continue
					}
					doc, live := idx.Docs[id]
					if !live {
						continue
					}
					if hasPending {
						if _, pending := idx.Pending[id]; pending {
							continue
						}
					}
					s := score
					if shardScore != nil {
						s *= shardScore(id)
					}
					collectHit(idx, id, doc, s, int(ord)+1)
				}
				continue
			}
			allLive := !hasPending && len(idx.Docs) == len(idx.Order)
			if sf == nil && shardScore == nil && !hasIdxBoost {
				if dm, isDM := search.PrepareDirectMatch(idx, q); isDM {
					if topScores != nil {
						dmHits, dmTotal := dm.EvalTopScores(idx, from+size, allLive, hasPending, hasMinScore, minScore)
						matched = dmHits
						total = dmTotal
						directTotal = true
						topScores = nil
						continue
					}
					if topSort != nil && !hasMinScore {
						dm.ForEachMatch(idx, allLive, hasPending, false, func(ord int32, _ float64) {
							topSort.AddOrdinal(idx, ord)
						})
						continue
					}
					if collectTotal && hasAggs && !hasMinScore && len(postFilter) == 0 && len(indices) == 1 &&
						aggs.CanEvaluateOrdinalMetrics(aggSpec, idx) {
						out, cnt, aerr := aggs.EvaluateOrdinalMetrics(aggSpec, idx, typedAggs, func(fn func(int32)) {
							dm.ForEachMatch(idx, allLive, hasPending, false, func(ord int32, _ float64) {
								fn(ord)
							})
						})
						if aerr != nil {
							positionAggParseError(aerr, bodyRaw)
							writeError(w, aerr)
							return
						}
						directAggOut = out
						total = cnt
						continue
					}
					needScore := !collectTotal || hasMinScore || hasAggs
					order := idx.Order
					dm.ForEachMatch(idx, allLive, hasPending, needScore, func(ord int32, score float64) {
						collectHit(idx, order[ord], nil, score, int(ord)+1)
					})
					continue
				}
				if df, isDF := search.PrepareDirectFilter(idx, q); isDF {
					if topScores != nil {
						dfHits, dfTotal := df.EvalTopScores(idx, from+size, allLive, hasPending, hasMinScore, minScore)
						matched = dfHits
						total = dfTotal
						directTotal = true
						topScores = nil
						continue
					}
					if topSort != nil && (!hasMinScore || df.Score >= minScore) {
						df.ForEachMatch(idx, allLive, hasPending, func(ord int32) {
							topSort.AddOrdinal(idx, ord)
						})
						continue
					}
					if collectTotal && hasAggs && (!hasMinScore || df.Score >= minScore) && len(postFilter) == 0 &&
						len(indices) == 1 && aggs.CanEvaluateOrdinalMetrics(aggSpec, idx) {
						out, cnt, aerr := aggs.EvaluateOrdinalMetrics(aggSpec, idx, typedAggs, func(fn func(int32)) {
							df.ForEachMatch(idx, allLive, hasPending, fn)
						})
						if aerr != nil {
							positionAggParseError(aerr, bodyRaw)
							writeError(w, aerr)
							return
						}
						directAggOut = out
						total = cnt
						continue
					}
					order := idx.Order
					df.ForEachMatch(idx, allLive, hasPending, func(ord int32) {
						collectHit(idx, order[ord], nil, df.Score, int(ord)+1)
					})
					continue
				}
				if topScores != nil {
					if dmm, isDMM := search.PrepareDirectMultiMatch(idx, q); isDMM {
						mmHits, mmTotal := dmm.EvalTopScores(idx, from+size, allLive, hasPending, hasMinScore, minScore)
						matched = mmHits
						total = mmTotal
						directTotal = true
						topScores = nil
						continue
					}
					if ds, isDS := search.PrepareDirectScore(idx, q); isDS {
						if dsHits, dsTotal, ok := ds.EvalTopScores(idx, from+size, allLive, hasPending, hasMinScore, minScore); ok {
							matched = dsHits
							total = dsTotal
							directTotal = true
							topScores = nil
							continue
						}
					}
				}
				if topSort == nil && !hasAggs && len(postFilter) == 0 && !hasMinScore &&
					len(indices) == 1 && !collectTotal {
					if kHits, isKnn, kErr := search.DirectKnnTopK(idx, q); kErr != nil {
						writeError(w, kErr)
						return
					} else if isKnn {
						matched = kHits
						total = len(kHits)
						directTotal = true
						topScores = nil
						continue
					}
				}
			}
			if simpleMatchAll && allLive && sf == nil && shardScore == nil && !hasMinScore && topSort != nil {
				afterPre, _ := body["search_after"].([]any)
				sHits, sTotal := search.EvalMatchAllTopSortParallel(idx, from+size, preSortSpecs, afterPre)
				topSort.SetResults(sHits, sTotal)
				continue
			}
			if simpleMatchAll && allLive && sf == nil && shardScore == nil && !hasMinScore &&
				!collectTotal && topScores == nil && topSort == nil {
				s := baseMatchAllScore
				if hasIdxBoost {
					s *= idxBoost
				}
				order := idx.Order
				if cap(matched) < len(matched)+len(order) {
					grown := make([]search.MultiHit, len(matched), len(matched)+len(order))
					copy(grown, matched)
					matched = grown
				}
				for pos, id := range order {
					matched = append(matched, search.MultiHit{Idx: idx, Id: id, Score: s, DocOrdinal: pos + 1})
				}
				continue
			}
			var evalTop func(*search.QueryCtx) (bool, float64, *apierr.Error)
			if !simpleMatchAll {
				var prepErr *apierr.Error
				evalTop, prepErr = plan.PrepareTopQuery(idx, q)
				if prepErr != nil {
					if isQueryShardCause(prepErr) {
						writeQueryShardError(w, idx, prepErr)
					} else {
						writeError(w, prepErr)
					}
					return
				}
			}
			for pos, id := range search.CandidateDocs(idx, q) {
				if pos&255 == 0 && ctx.Err() != nil {
					return
				}
				if !sf.allows(idx, id) {
					continue
				}
				var doc map[string]any
				if !allLive {
					var live bool
					doc, live = idx.Docs[id]
					if !live {
						continue
					}
					if hasPending {
						if _, pending := idx.Pending[id]; pending {
							continue
						}
					}
				}
				var ok bool
				var score float64
				if simpleMatchAll {
					ok = true
					score = baseMatchAllScore
				} else {
					qc := plan.ForDocOrdinal(idx, id, doc, pos+1)
					var err *apierr.Error
					if evalTop != nil {
						ok, score, err = evalTop(qc)
					} else {
						ok, score, err = qc.Eval(q)
					}
					if err != nil {
						if isQueryShardCause(err) {
							writeQueryShardError(w, idx, err)
						} else {
							writeError(w, err)
						}
						return
					}
				}
				if ok {
					if hasIdxBoost {
						score *= idxBoost
					}
					if shardScore != nil {
						score *= shardScore(id)
					}
					collectHit(idx, id, doc, score, pos+1)
				}
			}
		}
	}
	if ctx.Err() != nil {
		return
	}
	if topScores != nil {
		matched, total = topScores.Results()
	}
	if topSort != nil {
		matched, total = topSort.Results()
	}
	if !collectTotal && hasAggs && len(indices) > 0 {
		aggHits = make([]aggs.Hit, 0, len(matched))
		for _, h := range matched {
			aggHits = append(aggHits, aggs.Hit{Idx: h.Idx, ID: h.Id, Doc: h.Doc, Score: h.Score, Terms: aggTerms, Ordinal: h.DocOrdinal})
		}
	}
	if collectTotal && len(postFilter) > 0 {
		for _, h := range aggHits {
			ok, _, err := plan.ForDoc(h.Idx, h.ID, h.Doc).Eval(postFilter)
			if err != nil {
				writeError(w, err)
				return
			}
			if !ok {
				total--
			}
		}
	} else if len(postFilter) > 0 {
		kept := matched[:0]
		for _, h := range matched {
			qc := plan.ForDoc(h.Idx, h.Id, h.Doc)
			ok, _, err := qc.Eval(postFilter)
			if err != nil {
				writeError(w, err)
				return
			}
			if ok {
				kept = append(kept, h)
			}
		}
		matched = kept
	}

	var searchSortSpecs []search.SortSpec
	if topSort != nil {
		searchSortSpecs = preSortSpecs
	} else {
		var sortErr *apierr.Error
		searchSortSpecs, sortErr = search.ParseSortSpecs(body["sort"], urlQuery.Get("sort"))
		if serr := search.CheckSortClauses(bodyRaw); serr != nil {
			sortErr = serr
		}
		if sortErr != nil {
			writeError(w, sortErr)
			return
		}
	}
	hasScoreSort := false
	allScoreSort := len(searchSortSpecs) > 0
	for _, sp := range searchSortSpecs {
		if sp.Field == "_score" {
			hasScoreSort = true
		} else {
			allScoreSort = false
		}
	}
	sortedByField := len(searchSortSpecs) > 0 && (!allScoreSort || !searchSortSpecs[0].Desc)
	for _, sp := range searchSortSpecs {
		if sp.Field == "_shard_doc" && pitCtx == nil {
			writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
				Reason: "Validation Failed: 1: _shard_doc is only supported with point-in-time (PIT). Add a PIT or remove _shard_doc.;"})
			return
		}
	}
	if after, ok := body["search_after"].([]any); ok {
		if len(searchSortSpecs) == 0 {
			reason := "Sort must contain at least one field."
			writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
				Reason: reason, Phase: "query",
				RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason}})
			return
		}
		if len(after) != len(searchSortSpecs) {
			reason := fmt.Sprintf("search_after has %d value(s) but sort has %d.", len(after), len(searchSortSpecs))
			writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
				Reason: reason, Phase: "query",
				RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason}})
			return
		}
		if urlQuery.Get("scroll") != "" {
			reason := "`search_after` cannot be used in a scroll context."
			writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 500,
				Reason: reason, Phase: "query",
				RootCause: &apierr.Error{Type: "search_exception", Reason: reason}})
			return
		}
		if len(indices) > 0 {
			for i, sp := range searchSortSpecs {
				def, ok := mapping.FieldDef(indices[0], sp.Field)
				if !ok {
					continue
				}
				ft, _ := def["type"].(string)
				if mapping.IsNumericType(ft) && ft != "date" && ft != "date_nanos" {
					if _, conv := jsonv.ToFloat(after[i]); !conv {
						reason := "Failed to parse search_after value for field [" + sp.Field + "]."
						writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
							Reason: reason, Phase: "query",
							RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason}})
						return
					}
				}
			}
		}
		if from != 0 {
			reason := "`from` parameter must be set to 0 when `search_after` is used."
			writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 500,
				Reason: reason, Phase: "query",
				RootCause: &apierr.Error{Type: "search_exception", Reason: reason}})
			return
		}
	}
	shards += aggFailedShards
	failedShards := aggFailedShards
	partialReason := ""
	shardFailures := aggShardFailures
	if sortedByField {
		for _, sp := range searchSortSpecs {
			if sp.Field == "_score" || sp.Field == "_doc" || sp.Field == "_id" || sp.Field == "_index" || sp.Field == "_script" || sp.Field == "_geo_distance" || sp.Field == "_shard_doc" {
				continue
			}
			anyMapped := false
			for _, idx := range indices {
				if kerr := search.CheckKnnSort(idx, sp.Field); kerr != nil {
					writeError(w, kerr)
					return
				}
				if search.SortFieldMapped(idx, sp.Field) {
					anyMapped = true
					break
				}
			}
			if !anyMapped && sp.Unmapped == "" {
				reason := "No mapping found for [" + sp.Field + "] in order to sort on"
				writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
					Reason: reason, Phase: "query",
					RootCause: &apierr.Error{Type: "query_shard_exception", Reason: reason}})
				return
			}
			if !anyMapped || sp.Unmapped != "" {
				continue
			}
			for _, idx := range indices {
				if search.SortFieldMapped(idx, sp.Field) {
					continue
				}
				failedShards++
				partialReason = "No mapping found for [" + sp.Field + "] in order to sort on"
				shardFailures = append(shardFailures, map[string]any{
					"index":  idx.Name,
					"shard":  0,
					"reason": map[string]any{"type": "query_shard_exception", "reason": "No mapping found for [" + sp.Field + "] in order to sort on"},
				})
				kept := matched[:0]
				for _, h := range matched {
					if h.Idx != idx {
						kept = append(kept, h)
					}
				}
				matched = kept
			}
		}
	}
	if failedShards > 0 {
		allowPartial := true
		if v, ok := body["allow_partial_search_results"].(bool); ok {
			allowPartial = v
		}
		if vals, has := urlQuery["allow_partial_search_results"]; has {
			allowPartial = vals[0] != "false"
		}
		if !allowPartial {
			writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
				Reason: partialReason, Phase: "query",
				RootCause: &apierr.Error{Type: "query_shard_exception", Reason: partialReason}})
			return
		}
	}
	if sliceMax > 0 {
		kept := matched[:0]
		for _, h := range matched {
			n, err := strconv.Atoi(h.Id)
			if err != nil {
				n = int(search.HashString(h.Id))
			}
			if n%sliceMax == sliceID {
				kept = append(kept, h)
			}
		}
		matched = kept
	}
	terminateAfter := 0
	if n, ok := jsonv.ToFloat(body["terminate_after"]); ok {
		terminateAfter = int(n)
	}
	if v := urlQuery.Get("terminate_after"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			terminateAfter = n
		}
	}
	terminatedEarly := false
	if terminateAfter > 0 && len(matched) > terminateAfter {
		matched = matched[:terminateAfter]
		terminatedEarly = true
	}
	if !collectTotal && !matchAllPage && !directTotal && topScores == nil && topSort == nil {
		total = len(matched)
	}
	trackScores, _ := body["track_scores"].(bool)
	omitScores := sortedByField && !hasScoreSort && !trackScores
	maxScoreAllowed := len(searchSortSpecs) == 0 || trackScores ||
		(searchSortSpecs[0].Field == "_score" && searchSortSpecs[0].Desc)
	bestScore := math.Inf(-1)
	if matchAllPage && size > 0 && total > 0 {
		bestScore = matchAllScore
	}
	updateBestScore := func(hits []search.MultiHit) {
		if maxScoreAllowed && size > 0 {
			for _, h := range hits {
				if h.Score > bestScore {
					bestScore = h.Score
				}
			}
		}
	}
	if topSort == nil {
		after, _ := body["search_after"].([]any)
		if sortedByField && len(indices) == 1 && pitCtx == nil && scrollParam == "" {
			search.PrepareNumericSortColumns(indices[0], searchSortSpecs, after, len(matched))
		}
		if len(after) > 0 && len(searchSortSpecs) > 0 {
			updateBestScore(matched)
			kept := matched[:0]
			for _, h := range matched {
				if search.IsAfter(h, searchSortSpecs, after) {
					kept = append(kept, h)
				}
			}
			matched = kept
		}
		if rerr := search.ApplyRescore(matched, body); rerr != nil {
			writeError(w, rerr)
			return
		}
		updateBestScore(matched)
		if !sortedByField && !matchAllPage && !directTotal && topScores == nil {
			// Skip O(N log N) stable sort when all matched hits already have identical scores.
			alreadyOrdered := true
			for i := 1; i < len(matched); i++ {
				if matched[i].Score > matched[i-1].Score {
					alreadyOrdered = false
					break
				}
			}
			if !alreadyOrdered {
				sort.SliceStable(matched, func(i, j int) bool {
					return matched[i].Score > matched[j].Score
				})
			}
		}
		if sortedByField {
			limit := -1
			if scrollParam == "" && body["collapse"] == nil && !trackScores && !hasScoreSort {
				limit = from + size
			}
			var err *apierr.Error
			matched, err = search.SortHits(matched, searchSortSpecs, indices, limit)
			if err != nil {
				writeError(w, err)
				return
			}
		}
	}
	collapseFields := map[string]map[string]any{}
	collapseInner := map[string]map[string]any{}
	if body["collapse"] != nil {
		var cerr *apierr.Error
		matched, collapseFields, collapseInner, cerr = search.ApplyCollapse(matched, body)
		if cerr != nil {
			writeError(w, cerr)
			return
		}
	}

	if from > len(matched) {
		from = len(matched)
	}
	end := from + size
	if end > len(matched) {
		end = len(matched)
	}
	page := matched[from:end]

	srcIncludes, srcExcludes, omitSource, bodyHasSource := search.ParseSourceFilter(body)
	qIncludes, qExcludes, qOmit, qHas := sourceFilterFromQuery(urlQuery)
	if qHas || qOmit {
		srcIncludes, srcExcludes, omitSource = qIncludes, qExcludes, qOmit
	}
	requestSourceExplicit := bodyHasSource || qHas || qOmit
	if _, hasSF := body["script_fields"].(map[string]any); hasSF {
		if _, hasSrc := body["_source"]; !hasSrc && urlQuery.Get("_source") == "" {
			omitSource = true
		}
	}
	storedRaw, hasStored := body["stored_fields"]
	storedURL := urlQuery.Get("stored_fields")
	if storedURL != "" {
		storedRaw, hasStored = storedURL, true
	}
	storedNone := false
	storedNames := []string{}
	if hasStored {
		items := []any{}
		switch sv := storedRaw.(type) {
		case string:
			for _, part := range strings.Split(sv, ",") {
				items = append(items, strings.TrimSpace(part))
			}
		case []any:
			items = sv
		}
		for _, item := range items {
			name, _ := jsonv.ToString(item)
			if name == "_none_" {
				storedNone = true
			} else if name != "" {
				storedNames = append(storedNames, name)
			}
		}
		if _, hasSrc := body["_source"]; !hasSrc && urlQuery.Get("_source") == "" {
			omitSource = true
		}
	}
	if storedNone {
		srcTrue := false
		if v, ok := body["_source"].(bool); ok && v {
			srcTrue = true
		}
		if qv := urlQuery.Get("_source"); qv == "true" {
			srcTrue = true
		}
		if srcTrue {
			writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 500, Reason: "all shards failed",
				RootCause: &apierr.Error{Type: "search_exception", Reason: "[stored_fields] cannot be disabled if [_source] is requested"}})
			return
		}
	}
	hlCfg, hlParseErr := search.ParseHighlightConfig(body, query)
	if hlParseErr != nil {
		writeError(w, hlParseErr)
		return
	}
	if list, ok := body["fields"].([]any); ok {
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				if _, has := m["include_unmapped"]; has {
					reason := "[docvalues_field] unknown field [include_unmapped]"
					writeError(w, &apierr.Error{Type: "x_content_parse_exception", Status: 400, Reason: reason,
						RootCause: &apierr.Error{Type: "parsing_exception", Reason: reason}})
					return
				}
			}
		}
	}
	dvFields := parseFieldSpecs(body["docvalue_fields"])
	paramFields := parseFieldSpecs(body["fields"])
	if v := urlQuery.Get("docvalue_fields"); v != "" {
		items := []any{}
		for _, part := range strings.Split(v, ",") {
			items = append(items, strings.TrimSpace(part))
		}
		dvFields = parseFieldSpecs(items)
	}
	if v := urlQuery.Get("fields"); v != "" {
		items := []any{}
		for _, part := range strings.Split(v, ",") {
			items = append(items, strings.TrimSpace(part))
		}
		paramFields = parseFieldSpecs(items)
	}

	versionFlag := false
	if v, ok := body["version"].(bool); ok {
		versionFlag = v
	}
	if vals, has := urlQuery["version"]; has {
		versionFlag = vals[0] == "true"
	}
	explainFlag := false
	if v, ok := body["explain"].(bool); ok {
		explainFlag = v
	}
	if urlQuery.Get("explain") == "true" {
		explainFlag = true
	}
	seqNoTermFlag := false
	if v, ok := body["seq_no_primary_term"].(bool); ok {
		seqNoTermFlag = v
	}
	if vals, has := urlQuery["seq_no_primary_term"]; has {
		seqNoTermFlag = vals[0] == "true"
	}
	var maxScore any
	if maxScoreAllowed && len(indices) == 0 {
		maxScore = 0.0
	} else if !math.IsInf(bestScore, 0) && !math.IsNaN(bestScore) {
		maxScore = search.ScoreJSON(bestScore)
	}
	trackTotal := true
	trackTotalVal := 10000
	trackExplicit := false
	if scrollParam != "" {
		trackTotalVal = -1
	}
	if tv, has := body["track_total_hits"]; has {
		switch t := tv.(type) {
		case bool:
			trackTotal = t
			if t {
				trackTotalVal = -1
			}
		case float64:
			n := int(t)
			if n < 0 {
				writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: fmt.Sprintf("value must be >= 0, got %d", n)})
				return
			}
			trackTotalVal = n
			trackExplicit = true
		case json.Number:
			n64, err := t.Int64()
			if err != nil {
				writeError(w, &apierr.Error{Type: "number_format_exception", Status: 400,
					Reason: "For input string: \"" + t.String() + "\""})
				return
			}
			n := int(n64)
			if n < 0 {
				writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: fmt.Sprintf("value must be >= 0, got %d", n)})
				return
			}
			trackTotalVal = n
			trackExplicit = true
		case string:
			n, err := strconv.Atoi(t)
			if err != nil {
				writeError(w, &apierr.Error{Type: "number_format_exception", Status: 400,
					Reason: "For input string: \"" + t + "\""})
				return
			}
			if n < 0 {
				writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: fmt.Sprintf("value must be >= 0, got %d", n)})
				return
			}
			trackTotalVal = n
			trackExplicit = true
		}
	}
	if vals, has := urlQuery["track_total_hits"]; has {
		v := vals[0]
		if v == "false" {
			trackTotal = false
		} else if v != "true" {
			n, err := strconv.Atoi(v)
			if err != nil {
				writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: "Failed to parse int parameter [track_total_hits] with value [" + v + "]"})
				return
			}
			if n < 0 {
				writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: fmt.Sprintf("value must be >= 0, got %d", n)})
				return
			}
			trackTotalVal = n
			trackExplicit = true
		}
	}
	restInt = urlQuery.Get("rest_total_hits_as_int") == "true"
	if restInt && trackExplicit && trackTotalVal >= 0 && trackTotalVal < total {
		writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: fmt.Sprintf("[rest_total_hits_as_int] cannot be used if the tracking of total hits is not accurate, got %d", trackTotalVal)})
		return
	}
	totalObj := map[string]any{"value": total, "relation": "eq"}
	if trackTotalVal >= 0 && trackTotalVal < total {
		totalObj = map[string]any{"value": trackTotalVal, "relation": "gte"}
	}
	var totalOut any = totalObj
	if restInt {
		if trackExplicit {
			totalOut = totalObj["value"]
		} else {
			totalOut = total
		}
	}
	scriptFieldsSpec, _ := body["script_fields"].(map[string]any)
	var preparedSF *search.PreparedScriptFields
	hits := make([]any, 0, len(page))
	for _, h := range page {
		hitIncludes, hitExcludes, hitOmit := srcIncludes, srcExcludes, omitSource
		if !requestSourceExplicit {
			mInc, mExc, mEnabled := mappingSourceSpec(h.Idx)
			hitIncludes, hitExcludes = mInc, mExc
			if !mEnabled {
				hitOmit = true
			}
		}
		var rawSource json.RawMessage
		if !hitOmit && len(hitIncludes) == 0 && len(hitExcludes) == 0 && h.Doc == nil && pipe == nil {
			if raw := h.Idx.CompactDocs[h.Id]; len(raw) > 0 {
				rawSource = json.RawMessage(raw)
			}
		}
		var src any
		if !hitOmit {
			if rawSource != nil {
				src = rawSource
			} else {
				if h.Doc == nil {
					h.Doc, _ = h.Idx.DocSource(h.Id)
				}
				src = search.FilterSource(h.Doc, hitIncludes, hitExcludes)
			}
		}
		var scoreVal any = h.Score
		if omitScores {
			scoreVal = nil
		} else {
			scoreVal = search.ScoreJSON(h.Score)
		}
		entry := map[string]any{
			"_index": h.Idx.Name, "_id": h.Id, "_score": scoreVal,
		}
		if rv, ok := h.Idx.Routing[h.Id]; ok && rv != "" {
			entry["_routing"] = rv
		}
		if versionFlag {
			entry["_version"] = h.Idx.CurrentVersion(h.Id)
		}
		if seqNoTermFlag {
			entry["_seq_no"] = h.Idx.SeqNos[h.Id]
			entry["_primary_term"] = int64(1)
		}
		if ign := h.Idx.DocIgnored[h.Id]; len(ign) > 0 {
			vals := make([]any, 0, len(ign))
			for _, f := range ign {
				vals = append(vals, f)
			}
			entry["_ignored"] = vals
		}
		if explainFlag {
			hitShard := h.Idx.DocShard(h.Id)
			entry["_shard"] = "[" + h.Idx.Name + "][" + strconv.Itoa(hitShard) + "]"
			hitNode := "slopensearch-node-1"
			if snap.MultiNode {
				if m := shardChosenNode[h.Idx.Name]; m != nil && m[hitShard] != "" {
					hitNode = m[hitShard]
				} else {
					hitNode = snap.Local.ID
				}
			}
			entry["_node"] = hitNode
			if ss, ok := query["script_score"].(map[string]any); ok && len(query) == 1 {
				entry["_explanation"] = map[string]any{"value": search.ScoreJSON(h.Score),
					"description": "script score function, computed with script:\"" + scriptToString(ss["script"]) + "\"",
					"details":     []any{}}
			} else if kexp := search.KnnExplain(h.Idx, query, h.Id, h.Score); kexp != nil {
				entry["_explanation"] = kexp
			} else {
				field, term := explainLabel(query)
				qc := search.NewQueryCtxForDoc(h.Idx, h.Id, h.Doc)
				exp := qc.Bm25Explain(field, term, h.Score)
				exp["value"] = search.ScoreJSON(h.Score)
				entry["_explanation"] = exp
			}
		}
		if sortedByField {
			sortVals := make([]any, 0, len(searchSortSpecs))
			for _, sp := range searchSortSpecs {
				sortVals = append(sortVals, search.SortOutputValue(h, sp))
			}
			entry["sort"] = sortVals
		}
		if !hitOmit {
			entry["_source"] = src
		}
		if storedNone {
			delete(entry, "_id")
		}
		hitCtx := search.NewQueryCtxForDoc(h.Idx, h.Id, h.Doc)
		if hlCfg != nil && h.Idx.SourceEnabled() {
			if h.Doc == nil {
				h.Doc, _ = h.Idx.DocSource(h.Id)
				hitCtx.Doc = h.Doc
			}
			if hlErr := hlCfg.Validate(h.Idx); hlErr != nil {
				writeError(w, hlErr)
				return
			}
			hl := search.PercolateHighlights(hitCtx, query, hlCfg)
			if len(hl) == 0 {
				hl = hlCfg.Render(h.Idx, h.Doc)
			}
			if len(hl) > 0 {
				entry["highlight"] = hl
			}
		}
		if cf, ok := collapseFields[h.Id]; ok {
			if existing, ok := entry["fields"].(map[string]any); ok {
				for k, v := range cf {
					existing[k] = v
				}
			} else {
				entry["fields"] = cf
			}
		}
		nestedInner := search.CollectNestedInnerHits(hitCtx, query, omitScores)
		if joinInner := search.CollectJoinInnerHits(hitCtx, query, omitScores); len(joinInner) > 0 {
			if nestedInner == nil {
				nestedInner = map[string]any{}
			}
			for k, v := range joinInner {
				nestedInner[k] = v
			}
		}
		if ci, ok := collapseInner[h.Id]; ok {
			if nestedInner == nil {
				nestedInner = map[string]any{}
			}
			for k, v := range ci {
				nestedInner[k] = v
			}
		}
		if len(nestedInner) > 0 {
			entry["inner_hits"] = nestedInner
		}
		if len(dvFields) > 0 || len(paramFields) > 0 || len(storedNames) > 0 {
			out := map[string]any{}
			collect := func(specs []fieldSpec, fallback bool) *apierr.Error {
				for _, spec := range specs {
					names := []string{spec.name}
					if strings.ContainsAny(spec.name, "*?") {
						names = nil
						re := search.WildcardRegex(spec.name)
						for _, f := range search.MappedLeafFields(h.Idx) {
							if re.MatchString(f) {
								names = append(names, f)
							}
						}
						sort.Strings(names)
					}
					for _, name := range names {
						vals, found, derr := docValuesOutput(h.Idx, h.Id, name, spec, fallback)
						if derr != nil {
							return derr
						}
						if !found {
							continue
						}
						if existing, done := out[name]; done && !search.IsKnnVectorField(h.Idx, name) {
							if list, ok := existing.([]any); ok {
								out[name] = append(list, vals...)
								continue
							}
						}
						out[name] = vals
					}
				}
				return nil
			}
			if derr := collect(dvFields, false); derr != nil {
				writeError(w, derr)
				return
			}
			if derr := collect(paramFields, true); derr != nil {
				writeError(w, derr)
				return
			}
			for _, name := range storedNames {
				names := []string{name}
				if strings.ContainsAny(name, "*?") {
					names = nil
					re := search.WildcardRegex(name)
					for _, f := range search.MappedLeafFields(h.Idx) {
						if re.MatchString(f) {
							names = append(names, f)
						}
					}
					sort.Strings(names)
				}
				for _, n := range names {
					def, ok := mapping.FieldDef(h.Idx, n)
					if !ok {
						continue
					}
					stored, _ := def["store"].(bool)
					if !stored {
						continue
					}
					vals, found, derr := docValuesOutput(h.Idx, h.Id, n, fieldSpec{name: n}, true)
					if derr != nil {
						writeError(w, derr)
						return
					}
					if found {
						out[n] = vals
					}
				}
			}
			if len(out) > 0 {
				entry["fields"] = out
			}
		}
		if len(scriptFieldsSpec) > 0 {
			if preparedSF == nil {
				var serr *apierr.Error
				preparedSF, serr = search.PrepareScriptFields(h.Idx, scriptFieldsSpec)
				if serr != nil {
					writeError(w, serr)
					return
				}
			}
			got, serr := preparedSF.Eval(&plan, h)
			if serr != nil {
				writeError(w, serr)
				return
			}
			if len(got) == 0 {
				// nothing to add
			} else if existing, ok := entry["fields"].(map[string]any); ok {
				for k, v := range got {
					existing[k] = v
				}
			} else {
				entry["fields"] = got
			}
		}
		if slots := search.PercolateSlots(hitCtx, query); len(slots) > 0 {
			if existing, ok := entry["fields"].(map[string]any); ok {
				existing["_percolator_document_slot"] = slots
			} else {
				entry["fields"] = map[string]any{"_percolator_document_slot": slots}
			}
		}
		named := map[string]float64{}
		qcNamed := plan.ForDoc(h.Idx, h.Id, h.Doc)
		search.CollectNamedQueries(query, qcNamed, named)
		if pf, ok := body["post_filter"].(map[string]any); ok {
			search.CollectNamedQueries(pf, qcNamed, named)
		}
		if len(named) > 0 {
			if urlQuery.Get("include_named_queries_score") == "true" {
				scored := map[string]any{}
				for n, sc := range named {
					scored[n] = search.ScoreJSON(sc)
				}
				entry["matched_queries"] = scored
			} else {
				names := make([]string, 0, len(named))
				for n := range named {
					names = append(names, n)
				}
				entry["matched_queries"] = names
			}
		}
		hits = append(hits, entry)
	}

	shardsObj := shardStatusObject(shards, failedShards, shardFailures)
	if missingShardCount > 0 {
		shardsObj["total"] = shards + missingShardCount
		shardsObj["successful"] = shards - failedShards
	}
	resp := map[string]any{
		"took":      1,
		"timed_out": false,
		"_shards":   shardsObj,
		"hits": map[string]any{
			"total":     totalOut,
			"max_score": maxScore,
			"hits":      hits,
		},
	}

	if suggest.IsSuggestOnly(body) {
		resp["hits"] = map[string]any{"total": map[string]any{"value": 0, "relation": "eq"}, "max_score": nil, "hits": []any{}}
	}
	var aggIdx *model.Index
	if len(indices) > 0 {
		aggIdx = indices[0]
	}
	if aggIdx != nil {
		if hasAggs {
			var out map[string]any
			var err *apierr.Error
			if directAggOut != nil {
				out = directAggOut
			} else if allDocsDirectAggs {
				out, err = aggs.EvaluateAllDocs(aggSpec, aggIdx, typedAggs)
			} else {
				out, err = aggs.Evaluate(aggSpec, aggHits, aggIdx, "", typedAggs)
			}
			if err != nil {
				positionAggParseError(err, bodyRaw)
				writeError(w, err)
				return
			}
			if maxB := s.clusterMaxBuckets(); maxB > 0 {
				if got := countAggBuckets(out); got > maxB {
					writeError(w, &apierr.Error{
						Type:   "too_many_buckets_exception",
						Status: 503,
						Reason: fmt.Sprintf("Trying to create too many buckets. Must be less than or equal to: [%d] but was [%d]. This limit can be set by changing the [search.max_buckets] cluster level setting.", maxB, got),
					})
					return
				}
			}
			resp["aggregations"] = out
		}
		if suggestSpec, ok := body["suggest"].(map[string]any); ok {
			typed := urlQuery.Get("typed_keys") != "" && urlQuery.Get("typed_keys") != "false"
			sres, serr := suggest.Evaluate(suggestSpec, indices, typed, body)
			if serr != nil {
				writeError(w, serr)
				return
			}
			if len(sres) > 0 {
				resp["suggest"] = sres
			}
		}
	}

	if terminateAfter > 0 {
		resp["terminated_early"] = terminatedEarly
	}
	profileFlag := false
	if v, ok := body["profile"].(bool); ok {
		profileFlag = v
	}
	if profileFlag && len(indices) > 0 {
		resp["profile"] = search.BuildProfile(query, body, indices[0].Name)
	}
	if !trackTotal {
		if hm, ok := resp["hits"].(map[string]any); ok {
			if restInt {
				hm["total"] = -1
			} else {
				delete(hm, "total")
			}
		}
	}
	if pipe != nil {
		if perr := applySearchResponseProcessors(resp, pipe, pipeState); perr != nil {
			writeError(w, perr)
			return
		}
		if verbosePipeline {
			resp["processor_results"] = verboseResults
		}
	}
	orderSearchHits(resp)
	if scrollParam != "" {
		indexNames := make([]string, 0, len(indices))
		for _, idx := range indices {
			indexNames = append(indexNames, idx.Name)
		}
		ctx := &scrollContext{
			hits: matched, pos: end, size: size, total: total, restInt: restInt,
			omitScores: omitScores, maxScore: maxScore, shards: shardStatusObject(shards, failedShards, shardFailures),
			source: make(map[*model.Index]scrollSource, len(indices)), indexNames: indexNames,
		}
		for _, idx := range indices {
			src := scrollSource{includes: srcIncludes, excludes: srcExcludes, omit: omitSource}
			if !requestSourceExplicit {
				inc, exc, enabled := mappingSourceSpec(idx)
				src = scrollSource{includes: inc, excludes: exc, omit: !enabled || omitSource}
			}
			ctx.source[idx] = src
		}
		// Snapshot immutable CompactDocs bytes when no _source filtering is needed
		// so subsequent scroll pages stream directly without reflection or unmarshaling.
		canRawScroll := true
		for _, src := range ctx.source {
			if src.omit || len(src.includes) > 0 || len(src.excludes) > 0 {
				canRawScroll = false
				break
			}
		}
		if canRawScroll && len(matched) > end {
			raws := make([][]byte, len(matched))
			allHaveRaw := true
			for i := end; i < len(matched); i++ {
				h := matched[i]
				if raw := h.Idx.CompactDocs[h.Id]; len(raw) > 0 {
					raws[i] = raw
				} else {
					allHaveRaw = false
					break
				}
			}
			if allHaveRaw {
				ctx.rawSources = raws
			}
		}
		if ctx.rawSources == nil {
			for i := end; i < len(matched); i++ {
				if matched[i].Doc == nil {
					matched[i].Doc, _ = matched[i].Idx.DocSource(matched[i].Id)
				}
			}
		}
		if sortedByField {
			ctx.sortWidth = len(searchSortSpecs)
			ctx.sortValues = make([]any, 0, (len(matched)-end)*ctx.sortWidth)
			for _, h := range matched[end:] {
				for _, spec := range searchSortSpecs {
					ctx.sortValues = append(ctx.sortValues, search.SortOutputValue(h, spec))
				}
			}
			ctx.sortStart = end
		}
		resp["_scroll_id"] = s.storeScroll(ctx)
		writeJSON(w, 200, orderSearchResponse(resp))
		return
	}
	if pitID != "" {
		ordered := ojson.Object{{K: "pit_id", V: pitID}}
		for k, v := range resp {
			ordered = append(ordered, ojson.KV{K: k, V: v})
		}
		writeJSON(w, 200, ordered)
		return
	}

	if terminateAfter > 0 {
		ordered := ojson.Object{{K: "took", V: resp["took"]}, {K: "timed_out", V: resp["timed_out"]}, {K: "terminated_early", V: terminatedEarly}}
		for k, v := range resp {
			if k == "took" || k == "timed_out" || k == "terminated_early" {
				continue
			}
			ordered = append(ordered, ojson.KV{K: k, V: v})
		}
		writeJSON(w, 200, ordered)
		return
	}
	if _, ok := resp["suggest"]; ok {
		writeJSON(w, 200, orderSearchResponse(resp))
		return
	}
	writeJSON(w, 200, resp)
}

func validTimeoutString(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return false
	}
	switch s[i:] {
	case "ms", "s", "m", "h", "d":
		return true
	}
	return false
}

func isQueryShardCause(e *apierr.Error) bool {
	return e.Type == "mapper_parsing_exception" || e.Type == "query_shard_exception" || e.SearchFailure != ""
}

func jsonKeyValuePos(body []byte, key string) (int, int) {
	needle := []byte(`"` + key + `"`)
	idx := bytes.Index(body, needle)
	if idx < 0 {
		return 1, 0
	}
	i := idx + len(needle)
	for i < len(body) && (body[i] == ' ' || body[i] == '\t' || body[i] == '\r' || body[i] == '\n') {
		i++
	}
	if i < len(body) && body[i] == ':' {
		i++
	}
	for i < len(body) && (body[i] == ' ' || body[i] == '\t' || body[i] == '\r' || body[i] == '\n') {
		i++
	}
	line, col := 1, 1
	for j := 0; j < i; j++ {
		if body[j] == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}

func annotateQueryClause(err *apierr.Error, raw []byte) {
	if err.Clause == "" {
		return
	}
	line, col := 1, 0
	if len(raw) > 0 {
		if err.ClauseEnd {
			line, col = jsonClauseEndPos(raw, err.Clause)
		} else {
			line, col = jsonKeyValuePos(raw, err.Clause)
		}
	}
	err.Fields = map[string]any{"line": line, "col": col}
	if !err.NoCausedBy {
		err.CausedBy = &apierr.Error{Type: "named_object_not_found_exception",
			Reason: fmt.Sprintf("[%d:%d] unknown field [%s]", line, col, err.Clause)}
	}
}

func jsonClauseEndPos(body []byte, key string) (int, int) {
	needle := []byte(`"` + key + `"`)
	idx := bytes.Index(body, needle)
	if idx < 0 {
		return 1, 0
	}
	i := idx + len(needle)
	for i < len(body) && body[i] != ':' {
		i++
	}
	if i < len(body) {
		i++
	}
	for i < len(body) && (body[i] == ' ' || body[i] == '\t' || body[i] == '\r' || body[i] == '\n') {
		i++
	}
	if i >= len(body) || body[i] != '{' {
		return jsonKeyValuePos(body, key)
	}
	depth := 0
	inStr := false
	esc := false
	for ; i < len(body); i++ {
		ch := body[i]
		if inStr {
			if esc {
				esc = false
			} else if ch == '\\' {
				esc = true
			} else if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				line, col := 1, 1
				for j := 0; j < i; j++ {
					if body[j] == '\n' {
						line++
						col = 1
					} else {
						col++
					}
				}
				return line, col
			}
		}
	}
	return jsonKeyValuePos(body, key)
}

func writeQueryShardError(w http.ResponseWriter, idx *model.Index, cause *apierr.Error) {
	if cause.Shard != nil {
		writeJSON(w, cause.Shard.StatusCode(), cause.Shard.ResponseBody())
		return
	}
	if cause.SearchFailure != "" {
		writeCustomSearchFailure(w, idx, cause)
		return
	}
	innerType, innerReason := cause.Type, cause.Reason
	if cause.CausedBy != nil {
		innerType, innerReason = cause.CausedBy.Type, cause.CausedBy.Reason
	}
	if innerType == "illegal_argument_exception" && strings.HasPrefix(innerReason, "Failed to parse value [") &&
		strings.Contains(innerReason, "as only [true] or [false] are allowed.") {
		if i := strings.Index(innerReason, "["); i >= 0 {
			if j := strings.Index(innerReason[i+1:], "]"); j >= 0 {
				innerReason = "Can't parse boolean value [" + innerReason[i+1:i+1+j] + "], expected [true] or [false]"
			}
		}
	}
	rootType := "query_shard_exception"
	rootReason := "failed to create query: " + innerReason
	if cause.Type == "query_shard_exception" && cause.CausedBy == nil {
		rootReason = innerReason
	}
	shardType := "query_shard_exception"
	shardReasonText := rootReason
	shardCaused := ojson.Object{{"type", innerType}, {"reason", innerReason}}
	rootExtra := ojson.Object{{"index", idx.Name}, {"index_uuid", idx.UUID}}
	shardExtra := ojson.Object{{"index", idx.Name}, {"index_uuid", idx.UUID}}
	var topCaused ojson.Object
	if cause.Type == "parse_exception" {
		parseReason := cause.Reason
		parseInner := cause.Reason
		if cause.CausedBy != nil {
			parseInner = cause.CausedBy.Reason
		} else if !strings.Contains(parseReason, ": [") {
			parseReason = parseReason + ": [" + parseReason + "]"
		}
		innerCaused := ojson.Object{
			{"type", "illegal_argument_exception"},
			{"reason", parseInner},
			{"caused_by", ojson.Object{
				{"type", "date_time_parse_exception"},
				{"reason", "Failed to parse with all enclosed parsers"},
			}},
		}
		parseCaused := ojson.Object{
			{"type", "parse_exception"},
			{"reason", parseReason},
			{"caused_by", innerCaused},
		}
		rootType = "parse_exception"
		rootReason = parseReason
		rootExtra = nil
		topCaused = parseCaused
		if cause.CausedBy != nil {
			// Term-level date parsing fails while creating the shard query, so
			// the parse_exception is wrapped in a query_shard_exception.
			shardReasonText = "failed to create query: " + parseReason
			shardCaused = parseCaused
		} else {
			// Range date parsing fails at query parse time and is reported
			// directly as a parse_exception shard failure.
			shardType = "parse_exception"
			shardReasonText = parseReason
			shardCaused = innerCaused
			shardExtra = nil
		}
	}
	rootCauseObj := ojson.Object{{"type", rootType}, {"reason", rootReason}}
	rootCauseObj = append(rootCauseObj, rootExtra...)
	shardReasonObj := ojson.Object{{"type", shardType}, {"reason", shardReasonText}}
	shardReasonObj = append(shardReasonObj, shardExtra...)
	shardReasonObj = append(shardReasonObj, ojson.KV{"caused_by", shardCaused})
	if topCaused == nil {
		topCaused = shardReasonObj
	}
	errObj := ojson.Object{
		{"root_cause", []any{rootCauseObj}},
		{"type", "search_phase_execution_exception"},
		{"reason", "all shards failed"},
		{"phase", "query"},
		{"grouped", true},
		{"failed_shards", []any{ojson.Object{
			{"shard", 0},
			{"index", idx.Name},
			{"node", model.NodeID},
			{"reason", shardReasonObj},
		}}},
		{"caused_by", topCaused},
	}
	writeJSON(w, 400, ojson.Object{{"error", errObj}, {"status", 400}})
}

func writeCustomSearchFailure(w http.ResponseWriter, idx *model.Index, e *apierr.Error) {
	reason := e.Reason
	status := 400
	rootType := "exception"
	shardType := "exception"
	shardReason := reason
	var topCaused ojson.Object
	switch e.SearchFailure {
	case "fvf_unmapped":
		rootType = "exception"
		shardType = "query_shard_exception"
		shardReason = "failed to create query: " + reason
		topCaused = ojson.Object{{"type", "exception"}, {"reason", reason}}
	case "fvf_log":
		rootType = "illegal_argument_exception"
		shardType = "illegal_argument_exception"
		topCaused = ojson.Object{{"type", "illegal_argument_exception"}, {"reason", reason},
			{"caused_by", ojson.Object{{"type", "illegal_argument_exception"}, {"reason", reason}}}}
	case "fvf_missing":
		status = 500
		topCaused = ojson.Object{{"type", "exception"}, {"reason", reason}}
	default:
		topCaused = ojson.Object{{"type", e.Type}, {"reason", reason}}
	}
	failedReason := ojson.Object{{"type", shardType}, {"reason", shardReason}}
	if e.SearchFailure == "fvf_unmapped" {
		failedReason = append(failedReason,
			ojson.KV{"index", idx.Name}, ojson.KV{"index_uuid", idx.UUID},
			ojson.KV{"caused_by", ojson.Object{{"type", "exception"}, {"reason", reason}}})
	}
	errObj := ojson.Object{
		{"root_cause", []any{ojson.Object{{"type", rootType}, {"reason", reason}}}},
		{"type", "search_phase_execution_exception"},
		{"reason", "all shards failed"},
		{"phase", "query"},
		{"grouped", true},
		{"failed_shards", []any{ojson.Object{
			{"shard", 0},
			{"index", idx.Name},
			{"node", model.NodeID},
			{"reason", failedReason},
		}}},
		{"caused_by", topCaused},
	}
	writeJSON(w, status, ojson.Object{{"error", errObj}, {"status", status}})
}

func queryHighlightTerms(q any) []string {
	out := []string{}
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			for _, w := range strings.Fields(t) {
				out = append(out, w)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(q)
	return out
}

func shardStatusObject(total, failed int, failures []any) map[string]any {
	out := map[string]any{"total": total, "successful": total - failed, "skipped": 0, "failed": failed}
	if len(failures) > 0 {
		out["failures"] = failures
	}
	return out
}

func orderSearchHit(hit map[string]any) ojson.Object {
	keys := [...]string{"_shard", "_node", "_index", "_id", "_version", "_seq_no", "_primary_term", "_score",
		"_routing", "_source", "fields", "highlight", "sort", "matched_queries", "_explanation", "inner_hits"}
	ordered := make(ojson.Object, 0, len(hit))
	for _, key := range keys {
		if value, ok := hit[key]; ok {
			ordered = append(ordered, ojson.KV{K: key, V: value})
		}
	}
	if len(ordered) < len(hit) {
		for _, key := range jsonv.SortedKeys(hit) {
			if !slices.Contains(keys[:], key) {
				ordered = append(ordered, ojson.KV{K: key, V: hit[key]})
			}
		}
	}
	return ordered
}

func orderSearchHits(resp map[string]any) {
	hits, _ := resp["hits"].(map[string]any)
	list, _ := hits["hits"].([]any)
	for i, item := range list {
		if hit, ok := item.(map[string]any); ok {
			list[i] = orderSearchHit(hit)
		}
	}
}

// orderSearchResponse renders the top-level search response keys in the
// order OpenSearch writes them.
func orderSearchResponse(resp map[string]any) ojson.Object {
	first := []string{"_scroll_id", "took", "timed_out", "terminated_early", "_shards", "hits",
		"aggregations", "suggest", "profile"}
	out := ojson.Object{}
	seen := map[string]bool{}
	for _, k := range first {
		if v, ok := resp[k]; ok {
			out = append(out, ojson.KV{k, v})
			seen[k] = true
		}
	}
	for _, k := range jsonv.SortedKeys(resp) {
		if !seen[k] {
			out = append(out, ojson.KV{k, resp[k]})
		}
	}
	return out
}
