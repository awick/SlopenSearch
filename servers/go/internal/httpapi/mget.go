package httpapi

import (
	"fmt"
	"net/http"
	"strings"

	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/search"
)

var mgetParams = map[string]bool{
	"realtime": true, "preference": true, "refresh": true, "routing": true,
	"_source": true, "_source_includes": true, "_source_excludes": true,
	"stored_fields": true, "error_trace": true, "human": true, "pretty": true,
	"filter_path": true,
}

func validateMgetSourceFilters(includes, excludes []string) *apierr.Error {
	if len(includes) == 0 || len(excludes) == 0 {
		return nil
	}
	requested := make(map[string]struct{}, len(includes))
	for _, field := range includes {
		requested[field] = struct{}{}
	}
	for _, field := range excludes {
		if _, exists := requested[field]; exists {
			return &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: fmt.Sprintf("The same entry [%s] cannot be both included and excluded in _source.", field)}
		}
	}
	return nil
}

func (s *Server) handleMget(w http.ResponseWriter, r *http.Request, pathIndex string) {
	defer s.lockGetView(r)()
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w, r, "GET", "POST")
		return
	}
	if err := unknownParams(r, mgetParams); err != nil {
		writeError(w, err)
		return
	}
	params := r.URL.Query()
	urlInc, urlExc := sourcePatternsFromQuery(params)
	if err := validateMgetSourceFilters(urlInc, urlExc); err != nil {
		writeError(w, err)
		return
	}
	body, _, berr := readDocBody(r)
	if berr != nil {
		writeError(w, berr)
		return
	}
	for k := range body {
		if k != "docs" && k != "ids" {
			writeError(w, &apierr.Error{Type: "parsing_exception", Status: 400,
				Reason: "unknown key [" + k + "] for a START_ARRAY, expected [docs] or [ids]"})
			return
		}
	}
	var entries []map[string]any
	if raw, ok := body["docs"]; ok {
		arr, _ := raw.([]any)
		if len(arr) == 0 {
			writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
				Reason: "Validation Failed: 1: no documents to get;"})
			return
		}
		for i, e := range arr {
			m, ok := e.(map[string]any)
			if !ok {
				writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
					Reason: fmt.Sprintf("Validation Failed: 1: id is missing for doc %d;", i)})
				return
			}
			if m["_id"] == nil {
				writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
					Reason: fmt.Sprintf("Validation Failed: 1: id is missing for doc %d;", i)})
				return
			}
			if spec, ok := m["_source"].(map[string]any); ok {
				includes, excludes, _ := sourceSpecFromValue(spec)
				if err := validateMgetSourceFilters(includes, excludes); err != nil {
					writeError(w, err)
					return
				}
			}
			if pathIndex == "" {
				if _, ok := m["_index"]; !ok {
					writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
						Reason: fmt.Sprintf("Validation Failed: 1: index is missing for doc %d;", i)})
					return
				}
			}
			entries = append(entries, m)
		}
	} else if raw, ok := body["ids"]; ok {
		arr, _ := raw.([]any)
		if len(arr) == 0 || pathIndex == "" {
			if pathIndex == "" {
				writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
					Reason: "Validation Failed: 1: index is missing for doc 0;"})
				return
			}
			writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
				Reason: "Validation Failed: 1: no documents to get;"})
			return
		}
		for _, e := range arr {
			id, ok := jsonv.ScalarString(e)
			if !ok {
				writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: "ids array element should only contain ids"})
				return
			}
			entries = append(entries, map[string]any{"_id": id})
		}
	} else {
		writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: no documents to get;"})
		return
	}
	urlOmit := params.Get("_source") == "false"
	urlStored := params.Get("stored_fields")
	urlSourceExplicit := params.Has("_source") || params.Has("_source_includes") || params.Has("_source_excludes")
	urlRouting, urlRoutingPresent := params.Get("routing"), params.Has("routing")
	realtime := params.Get("realtime") != "false"
	docs := make([]any, 0, len(entries))
	for _, e := range entries {
		idxName, _ := e["_index"].(string)
		if idxName == "" {
			idxName = pathIndex
		}
		id, _ := jsonv.ScalarString(e["_id"])
		doc := map[string]any{"_index": idxName, "_id": id}
		idx, rerr := s.resolveReadTarget(idxName)
		if rerr != nil {
			doc["error"] = errorObject(rerr)
			docs = append(docs, doc)
			continue
		}
		doc["_index"] = idx.Name
		routing, hasRouting := e["routing"].(string)
		if !hasRouting {
			routing, hasRouting = urlRouting, urlRoutingPresent
		}
		if !hasRouting {
			if idx.RoutingRequired() {
				doc["error"] = errorObject(routingMissing(idx, id))
				docs = append(docs, doc)
				continue
			}
			routing = id
		}
		src, found := idx.DocSource(id)
		if !found || (idx.NumShards() > 1 && idx.ShardForExplicitRouting(id, routing) != idx.DocShard(id)) {
			doc["found"] = false
			docs = append(docs, doc)
			continue
		}
		if !realtime {
			if _, pending := idx.Pending[id]; pending {
				doc["found"] = false
				docs = append(docs, doc)
				continue
			}
		}
		doc["_version"] = idx.CurrentVersion(id)
		doc["_seq_no"] = idx.SeqNos[id]
		term := idx.PrimaryTerms[id]
		if term == 0 {
			term = 1
		}
		doc["_primary_term"] = term
		doc["found"] = true
		inc, exc, omit := urlInc, urlExc, urlOmit
		perSource, perSourceExplicit := e["_source"]
		if perSourceExplicit {
			inc, exc, omit = sourceSpecFromValue(perSource)
		}
		storedRaw := urlStored
		if v, ok := e["stored_fields"]; ok {
			switch t := v.(type) {
			case []any:
				var parts []string
				for _, x := range t {
					if s, ok := x.(string); ok {
						parts = append(parts, s)
					}
				}
				storedRaw = strings.Join(parts, ",")
			case string:
				storedRaw = t
			}
		}
		if idx.SourceEnabled() && !omit && (storedRaw == "" || perSourceExplicit || urlSourceExplicit) {
			doc["_source"] = search.FilterSource(src, inc, exc)
		}
		if fields := storedFieldsFor(idx, src, storedSpec(storedRaw, idx)); fields != nil {
			doc["fields"] = fields
		}
		if rr, ok := idx.Routing[id]; ok && rr != "" {
			doc["_routing"] = rr
		}
		docs = append(docs, doc)
	}
	writeJSON(w, 200, map[string]any{"docs": docs})
}

func errorObject(e *apierr.Error) map[string]any {
	rc := e
	if e.RootCause != nil {
		rc = e.RootCause
	}
	out := map[string]any{"type": e.Type, "reason": e.Reason,
		"root_cause": []any{map[string]any{"type": rc.Type, "reason": rc.Reason}}}
	if e.Fields != nil {
		for k, v := range e.Fields {
			out[k] = v
		}
	}
	if e.CausedBy != nil {
		out["caused_by"] = errorObject(e.CausedBy)
	}
	return out
}
