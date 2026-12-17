package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"slopensearch/internal/apierr"
	"slopensearch/internal/model"
	"slopensearch/internal/search"
)

type scrollContext struct {
	hits       []search.MultiHit
	rawSources [][]byte // optional immutable raw JSON per hit (same len as hits)
	pos        int
	size       int
	total      int
	restInt    bool
	omitScores bool
	maxScore   any
	shards     map[string]any
	source     map[*model.Index]scrollSource
	sortWidth  int
	sortStart  int
	sortValues []any
	indexNames []string
}

type scrollSource struct {
	includes, excludes []string
	omit               bool
}

func (s *Server) newScrollID() string {
	s.scrollMu.Lock()
	defer s.scrollMu.Unlock()
	s.scrollCounter++
	return fmt.Sprintf("slopensearch-scroll-%d", s.scrollCounter)
}

func (s *Server) storeScroll(ctx *scrollContext) string {
	sid := s.newScrollID()
	s.scrollMu.Lock()
	s.scrolls[sid] = ctx
	s.scrollMu.Unlock()
	return sid
}

func parseKeepAlive(v string) (time.Duration, bool) {
	if v == "" {
		return time.Minute, true
	}
	i := 0
	for i < len(v) && v[i] >= '0' && v[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(v[:i])
	if err != nil {
		return 0, false
	}
	unit := v[i:]
	var mult time.Duration
	switch unit {
	case "ms":
		mult = time.Millisecond
	case "s":
		mult = time.Second
	case "m":
		mult = time.Minute
	case "h":
		mult = time.Hour
	case "d":
		mult = 24 * time.Hour
	case "w":
		mult = 7 * 24 * time.Hour
	default:
		return 0, false
	}
	return time.Duration(n) * mult, true
}

func validateScrollParams(r *http.Request, body map[string]any, from, size int) *apierr.Error {
	keep := r.URL.Query().Get("scroll")
	d, ok := parseKeepAlive(keep)
	if !ok {
		return &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "failed to parse [" + keep + "]"}
	}
	if d > 24*time.Hour {
		reason := fmt.Sprintf("Keep alive for request (%s) is too large. It must be less than (1d).", keep)
		return &apierr.Error{Type: "search_phase_execution_exception", Status: 400, Reason: reason,
			RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason}}
	}
	if from != 0 {
		return &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: using [from] is not allowed in a scroll context;"}
	}
	if _, has := r.URL.Query()["request_cache"]; has {
		return &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: [request_cache] cannot be used in a scroll context;"}
	}
	if size == 0 {
		return &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: [size] cannot be [0] in a scroll context;"}
	}
	if tv, has := body["track_total_hits"]; has {
		if b, ok := tv.(bool); !ok || !b {
			return &apierr.Error{Type: "action_request_validation_exception", Status: 400,
				Reason: "Validation Failed: 1: disabling [track_total_hits] is not allowed in a scroll context;"}
		}
	}
	if _, has := r.URL.Query()["track_total_hits"]; has {
		return &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: disabling [track_total_hits] is not allowed in a scroll context;"}
	}
	if body["collapse"] != nil {
		reason := "cannot use `collapse` in a scroll context"
		return &apierr.Error{Type: "search_phase_execution_exception", Status: 500, Reason: reason,
			RootCause: &apierr.Error{Type: "search_exception", Reason: reason}}
	}
	return nil
}

func (s *Server) handleScroll(w http.ResponseWriter, r *http.Request, rest []string) {
	switch r.Method {
	case http.MethodDelete:
		s.clearScroll(w, r, rest)
		return
	case http.MethodGet, http.MethodPost:
	default:
		methodNotAllowed(w, r, "GET", "POST", "DELETE")
		return
	}
	body, apiErr := readJSON(r)
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	sid := r.URL.Query().Get("scroll_id")
	if len(rest) > 0 && rest[0] != "" {
		sid = rest[0]
	}
	if sid == "" {
		if v, ok := body["scroll_id"].(string); ok {
			sid = v
		}
	}
	if sid == "" {
		writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: scrollId is missing;"})
		return
	}
	if !strings.HasPrefix(sid, "slopensearch-scroll-") {
		writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "Cannot parse scroll id"})
		return
	}
	keep := r.URL.Query().Get("scroll")
	if keep == "" {
		keep, _ = body["scroll"].(string)
	}
	if keep != "" {
		if d, ok := parseKeepAlive(keep); !ok {
			writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "failed to parse [" + keep + "]"})
			return
		} else if d > 24*time.Hour {
			s.scrollMu.Lock()
			delete(s.scrolls, sid)
			s.scrollMu.Unlock()
			reason := fmt.Sprintf("Keep alive for request (%s) is too large. It must be less than (1d).", keep)
			writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 400, Reason: reason,
				RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason}})
			return
		}
	}
	access := scopedIndexAccess(r)
	s.scrollMu.Lock()
	ctx, ok := s.scrolls[sid]
	if !ok {
		s.scrollMu.Unlock()
		reason := "No search context found for id [" + sid + "]"
		writeError(w, &apierr.Error{Type: "search_phase_execution_exception", Status: 404, Reason: reason,
			RootCause: &apierr.Error{Type: "search_context_missing_exception", Reason: reason}})
		return
	}
	if access != nil {
		if err := access.checkIndexNames(ctx.indexNames, scrollAction); err != nil {
			s.scrollMu.Unlock()
			writeError(w, err)
			return
		}
	}
	start := ctx.pos
	end := start + ctx.size
	if start > len(ctx.hits) {
		start = len(ctx.hits)
	}
	if end > len(ctx.hits) {
		end = len(ctx.hits)
	}
	page := ctx.hits[start:end]
	var rawPage [][]byte
	if len(ctx.rawSources) >= end {
		rawPage = ctx.rawSources[start:end]
	}
	ctx.pos = end
	restInt := ctx.restInt || r.URL.Query().Get("rest_total_hits_as_int") == "true"
	total := ctx.total
	s.scrollMu.Unlock()

	// Fast zero-reflection JSON streaming path for scroll pages when raw
	// immutable CompactDocs bytes are available and no pretty/filter_path
	// post-processing is requested.
	if rawPage != nil && ctx.sortWidth == 0 && !paramBool(r, "pretty") &&
		r.URL.Query().Get("filter_path") == "" && r.URL.Query().Get("format") == "" {
		shardsJSON, _ := json.Marshal(ctx.shards)
		maxScoreJSON, _ := json.Marshal(ctx.maxScore)
		buf := make([]byte, 0, len(page)*320+256)
		buf = append(buf, `{"_scroll_id":`...)
		buf = strconv.AppendQuote(buf, sid)
		buf = append(buf, `,"took":1,"timed_out":false,"_shards":`...)
		buf = append(buf, shardsJSON...)
		buf = append(buf, `,"hits":{"total":`...)
		if restInt {
			buf = strconv.AppendInt(buf, int64(total), 10)
		} else {
			buf = append(buf, `{"value":`...)
			buf = strconv.AppendInt(buf, int64(total), 10)
			buf = append(buf, `,"relation":"eq"}`...)
		}
		buf = append(buf, `,"max_score":`...)
		buf = append(buf, maxScoreJSON...)
		buf = append(buf, `,"hits":[`...)
		for i, h := range page {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = append(buf, `{"_index":`...)
			buf = strconv.AppendQuote(buf, h.Idx.Name)
			buf = append(buf, `,"_id":`...)
			buf = strconv.AppendQuote(buf, h.Id)
			buf = append(buf, `,"_score":`...)
			if ctx.omitScores {
				buf = append(buf, "null"...)
			} else if h.Score == 1.0 {
				buf = append(buf, "1.0"...)
			} else if h.Score == 0.0 {
				buf = append(buf, "0.0"...)
			} else {
				scoreJSON, _ := json.Marshal(search.ScoreJSON(h.Score))
				buf = append(buf, scoreJSON...)
			}
			if raw := rawPage[i]; len(raw) > 0 {
				buf = append(buf, `,"_source":`...)
				buf = append(buf, raw...)
			}
			buf = append(buf, '}')
		}
		buf = append(buf, "]}}"...)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(200)
		_, _ = w.Write(buf)
		return
	}

	hits := make([]any, 0, len(page))
	for i, h := range page {
		var score any
		if !ctx.omitScores {
			score = search.ScoreJSON(h.Score)
		}
		hit := map[string]any{"_index": h.Idx.Name, "_id": h.Id, "_score": score}
		if src := ctx.source[h.Idx]; !src.omit {
			if rawPage != nil && len(rawPage[i]) > 0 {
				hit["_source"] = json.RawMessage(rawPage[i])
			} else {
				doc := h.Doc
				if doc == nil {
					doc, _ = h.Idx.DocSource(h.Id)
				}
				hit["_source"] = search.FilterSource(doc, src.includes, src.excludes)
			}
		}
		if ctx.sortWidth > 0 {
			pos := (start + i - ctx.sortStart) * ctx.sortWidth
			hit["sort"] = ctx.sortValues[pos : pos+ctx.sortWidth]
		}
		hits = append(hits, orderSearchHit(hit))
	}
	var totalOut any = map[string]any{"value": total, "relation": "eq"}
	if restInt {
		totalOut = total
	}
	resp := map[string]any{
		"_scroll_id": sid,
		"took":       1,
		"timed_out":  false,
		"_shards":    ctx.shards,
		"hits": map[string]any{
			"total":     totalOut,
			"max_score": ctx.maxScore,
			"hits":      hits,
		},
	}
	writeJSON(w, 200, orderSearchResponse(resp))
}

func (s *Server) clearScroll(w http.ResponseWriter, r *http.Request, rest []string) {
	body, _ := readJSON(r)
	var ids []string
	if len(rest) > 0 && rest[0] != "" {
		ids = append(ids, rest[0])
	}
	if raw, ok := body["scroll_id"]; ok {
		switch t := raw.(type) {
		case string:
			ids = append(ids, t)
		case []any:
			for _, v := range t {
				if sv, ok := v.(string); ok {
					ids = append(ids, sv)
				}
			}
		}
	}
	if len(ids) == 0 {
		writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: no scroll ids specified;"})
		return
	}
	for _, id := range ids {
		if !strings.HasPrefix(id, "slopensearch-scroll-") {
			writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "Cannot parse scroll id"})
			return
		}
	}
	access := scopedIndexAccess(r)
	freed := 0
	s.scrollMu.Lock()
	if access != nil {
		for _, id := range ids {
			if ctx, ok := s.scrolls[id]; ok {
				if err := access.checkIndexNames(ctx.indexNames, scrollClearAction); err != nil {
					s.scrollMu.Unlock()
					writeError(w, err)
					return
				}
			}
		}
	}
	for _, id := range ids {
		if _, ok := s.scrolls[id]; ok {
			delete(s.scrolls, id)
			freed++
		}
	}
	s.scrollMu.Unlock()
	status := 404
	if freed > 0 {
		status = 200
	}
	writeJSON(w, status, map[string]any{"succeeded": true, "num_freed": freed})
}
