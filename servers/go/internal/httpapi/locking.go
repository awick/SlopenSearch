package httpapi

import (
	"net/http"
	"sort"
	"strings"

	"slopensearch/internal/model"
)

// Two-level hierarchical locking protocol:
//   - Server.mu (RWMutex) guards cluster-level maps (Indices, DataStreams,
//     Templates, ClusterSettings). Cluster-wide mutations take Server.mu.Lock().
//   - model.Index.Mu (RWMutex) guards a single index's documents, mappings,
//     settings, and caches while Server.mu.RLock() is held.
//   - Lock ordering: always acquire Server.mu before any Index.Mu; when locking
//     multiple indices, always lock in ascending Index.Name order.
//   - Because every per-index operation holds Server.mu.RLock(), any caller
//     holding Server.mu.Lock() automatically has exclusive access to all
//     indices without needing to lock individual Index.Mu mutexes.

// lockAllIndicesRead acquires Server.mu.RLock() and Index.Mu.RLock() on every
// index in sorted Name order, returning an unlock function.
func (s *Server) lockAllIndicesRead() func() {
	s.mu.RLock()
	n := len(s.Indices)
	if n == 0 {
		return s.mu.RUnlock
	}
	locked := make([]*model.Index, 0, n)
	for _, idx := range s.Indices {
		locked = append(locked, idx)
	}
	if n > 1 {
		sort.Slice(locked, func(i, j int) bool { return locked[i].Name < locked[j].Name })
	}
	for _, idx := range locked {
		idx.Mu.RLock()
	}
	return func() {
		for i := len(locked) - 1; i >= 0; i-- {
			locked[i].Mu.RUnlock()
		}
		s.mu.RUnlock()
	}
}

// lockSingleIndexWrite acquires Server.mu.RLock() + idx.Mu.Lock() when name
// refers to an existing concrete non-data-stream index. Otherwise it falls
// back to Server.mu.Lock() so auto-creation, aliases, and data streams work
// without races.
func (s *Server) lockSingleIndexWrite(name string) func() {
	if name != "" {
		s.mu.RLock()
		if idx, ok := s.Indices[name]; ok && idx.DataStream == "" {
			idx.Mu.Lock()
			return func() {
				idx.Mu.Unlock()
				s.mu.RUnlock()
			}
		}
		s.mu.RUnlock()
	}
	s.mu.Lock()
	return s.mu.Unlock
}

// lockBulkWrite acquires a per-index write lock when every action in the bulk
// request targets the same existing concrete non-data-stream index; otherwise
// it falls back to Server.mu.Lock().
func (s *Server) lockBulkWrite(actions []bulkAction) func() {
	if len(actions) > 0 {
		target := actions[0].indexName
		same := target != ""
		if same {
			for i := 1; i < len(actions); i++ {
				if actions[i].indexName != target {
					same = false
					break
				}
			}
		}
		if same {
			return s.lockSingleIndexWrite(target)
		}
	}
	s.mu.Lock()
	return s.mu.Unlock
}

// lockSearchViewForTarget locks only the target index when searching a single
// concrete index without a PIT, allowing concurrent writes to other indices.
func (s *Server) lockSearchViewForTarget(target string, pit *pitContext) func() {
	if pit != nil && pit.snap != nil {
		return s.lockSearchFor(pit)
	}
	if target != "" && !strings.ContainsAny(target, ",*?-+") {
		s.mu.RLock()
		if idx, ok := s.Indices[target]; ok {
			idx.Mu.RLock()
			if !idx.HasStale() {
				return func() {
					idx.Mu.RUnlock()
					s.mu.RUnlock()
				}
			}
			idx.Mu.RUnlock()
			idx.Mu.Lock()
			v := idx.EnterSearchView()
			return func() {
				if v != nil {
					v.Leave()
				}
				idx.Mu.Unlock()
				s.mu.RUnlock()
			}
		}
		s.mu.RUnlock()
	}
	return s.lockSearchView()
}

// lockGetViewForTarget locks only the target index when getting a document
// from a single concrete index, allowing concurrent writes to other indices.
func (s *Server) lockGetViewForTarget(name string, r *http.Request) func() {
	if name != "" {
		s.mu.RLock()
		if idx, ok := s.Indices[name]; ok {
			if r.URL.Query().Get("realtime") == "false" {
				idx.Mu.RLock()
				if !idx.HasStale() {
					return func() {
						idx.Mu.RUnlock()
						s.mu.RUnlock()
					}
				}
				idx.Mu.RUnlock()
				idx.Mu.Lock()
				v := idx.EnterSearchView()
				return func() {
					if v != nil {
						v.Leave()
					}
					idx.Mu.Unlock()
					s.mu.RUnlock()
				}
			}
			idx.Mu.RLock()
			return func() {
				idx.Mu.RUnlock()
				s.mu.RUnlock()
			}
		}
		s.mu.RUnlock()
	}
	return s.lockGetView(r)
}
