package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"

	"slopensearch/internal/apierr"
	"slopensearch/internal/model"
)

const searchReadAction = "indices:data/read/search"
const pitCreateAction = "indices:data/read/point_in_time/create"
const pitDeleteAction = "indices:data/read/point_in_time/delete"
const scrollAction = "indices:data/read/scroll"
const scrollClearAction = "indices:data/read/scroll/clear"
const documentReadAction = "indices:data/read/get"
const documentIndexAction = "indices:data/write/index"
const documentUpdateAction = "indices:data/write/update"
const documentDeleteAction = "indices:data/write/delete"
const bulkWriteAction = "indices:data/write/bulk"

type indexAccessKey struct{}

type indexAccess struct {
	user    string
	allowed func(action, index string) bool
}

// WithIndexAccess carries a restricted user's policy to the index resolver.
func WithIndexAccess(r *http.Request, user string, allowed func(action, index string) bool) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), indexAccessKey{}, &indexAccess{user, allowed}))
}

func scopedIndexAccess(r *http.Request) *indexAccess {
	access, _ := r.Context().Value(indexAccessKey{}).(*indexAccess)
	return access
}

func (a *indexAccess) denied(action string) *apierr.Error {
	return &apierr.Error{Type: "security_exception", Status: 403,
		Reason: "no permissions for [" + action + "] and " + a.user}
}

func bulkDocumentAction(op string) string {
	switch op {
	case "delete":
		return documentDeleteAction
	case "update":
		return documentUpdateAction
	default:
		return documentIndexAction
	}
}

func (s *Server) lockScopedWrite(name string, access *indexAccess) func() {
	if access == nil {
		return s.lockSingleIndexWrite(name)
	}
	// An ingest pipeline can change the target after the initial check.
	s.mu.Lock()
	return s.mu.Unlock
}

// authorizeWriteTarget runs under the same state lock as the write. A scoped
// write role can act on existing indices and cannot auto-create indices.
func (s *Server) authorizeWriteTarget(access *indexAccess, name, action string, bulk bool) *apierr.Error {
	if access == nil {
		return nil
	}
	idx, err := s.resolveExistingWriteTarget(name)
	resolved := name
	if idx != nil {
		resolved = idx.Name
	}
	if bulk && !access.allowed(bulkWriteAction, resolved) {
		return access.denied(bulkWriteAction)
	}
	if !access.allowed(action, resolved) {
		return access.denied(action)
	}
	if err != nil {
		return err
	}
	if idx == nil {
		if action == documentDeleteAction {
			return errIndexNotFoundNamed(name)
		}
		return access.denied("indices:admin/create")
	}
	return nil
}

func (a *indexAccess) checkIndices(indices []*model.Index) *apierr.Error {
	for _, idx := range indices {
		if !a.allowed(searchReadAction, idx.Name) {
			return a.denied(searchReadAction)
		}
	}
	return nil
}

func (a *indexAccess) checkIndexNames(names []string, action string) *apierr.Error {
	for _, name := range names {
		if !a.allowed(action, name) {
			return a.denied(action)
		}
	}
	return nil
}

// checkLookups validates cross-index reads in the effective query, including
// queries introduced by a search pipeline, alias filter, wrapper, or percolator.
func (a *indexAccess) checkLookups(value any) *apierr.Error {
	switch v := value.(type) {
	case map[string]any:
		if wrapper, ok := v["wrapper"].(map[string]any); ok {
			if raw, ok := wrapper["query"].(string); ok {
				decoded, err := base64.StdEncoding.DecodeString(raw)
				if err != nil {
					decoded = []byte(raw)
				}
				var inner map[string]any
				if json.Unmarshal(decoded, &inner) == nil && inner != nil {
					if err := a.checkLookups(inner); err != nil {
						return err
					}
				}
			}
		}
		if perc, ok := v["percolate"].(map[string]any); ok {
			if name, _ := perc["index"].(string); name != "" && !a.allowed(documentReadAction, name) {
				return a.denied(documentReadAction)
			}
		}
		if terms, ok := v["terms"].(map[string]any); ok {
			for _, val := range terms {
				if lookup, ok := val.(map[string]any); ok {
					if name, _ := lookup["index"].(string); name != "" && !a.allowed(documentReadAction, name) {
						return a.denied(documentReadAction)
					}
				}
			}
		}
		if shape, ok := v["indexed_shape"].(map[string]any); ok {
			if name, _ := shape["index"].(string); name != "" && !a.allowed(documentReadAction, name) {
				return a.denied(documentReadAction)
			}
		}
		if mlt, ok := v["more_like_this"].(map[string]any); ok {
			for _, kind := range []string{"like", "unlike"} {
				if err := a.checkDocumentRefs(mlt[kind], documentReadAction); err != nil {
					return err
				}
			}
		}
		if pinned, ok := v["pinned"].(map[string]any); ok {
			if err := a.checkDocumentRefs(pinned["docs"], searchReadAction); err != nil {
				return err
			}
		}
		for _, child := range v {
			if err := a.checkLookups(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range v {
			if err := a.checkLookups(child); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *indexAccess) checkDocumentRefs(value any, action string) *apierr.Error {
	if refs, ok := value.([]any); ok {
		for _, ref := range refs {
			if err := a.checkDocumentRefs(ref, action); err != nil {
				return err
			}
		}
	}
	if ref, ok := value.(map[string]any); ok {
		if index, _ := ref["_index"].(string); index != "" && !a.allowed(action, index) {
			return a.denied(action)
		}
	}
	return nil
}
