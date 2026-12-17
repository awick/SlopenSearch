package httpapi

// Wiring of internal/storage: opening the data directory, which
// requests are followed by a journal write.

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"slopensearch/internal/apierr"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/search"
	"slopensearch/internal/storage"
)

// processID is the node's process.id. Inside a container the server usually
// runs as PID 1 on every start; a restart must still be observable, so PID 1
// is replaced by a plausible PID derived from the start time.
var processID = func() int {
	if pid := os.Getpid(); pid > 1 {
		return pid
	}
	return 2 + int(time.Now().UnixNano()/1000%4194000)
}()

// PersistenceDescription says where the state is kept, for the startup line.
func (s *Server) PersistenceDescription() string {
	if s.persist == nil {
		return " (in memory)"
	}
	if abs, err := filepath.Abs(s.persist.Dir()); err == nil {
		return " (data in " + abs + ")"
	}
	return " (data in " + s.persist.Dir() + ")"
}

// OpenPersistence loads the state stored in dir (creating it if needed) and
// starts journaling. An empty dir disables persistence.
func (s *Server) OpenPersistence(dir string) error {
	if dir == "" {
		return nil
	}
	locks := storage.Locks{State: &s.mu, Ingest: &s.ingestMu, Scripts: &s.scriptsMu}
	p, err := storage.Open(dir, &s.State, locks, mapping.RecomputeAllDocValues)
	if err != nil {
		return err
	}
	for _, idx := range s.Indices {
		search.WarmTextPostings(idx)
	}
	s.persist = p
	return nil
}

// FlushPersistence flushes any async-durability journal frames to disk.
func (s *Server) FlushPersistence() error {
	if s.persist == nil {
		return nil
	}
	return s.persist.Flush()
}

// markWalDoc records a modified document for incremental WAL journaling only
// when persistence is enabled, avoiding unbounded dirty-set growth in memory-only mode.
func (s *Server) markWalDoc(idx *model.Index, id string) {
	if s.persist != nil {
		idx.MarkWalDoc(id)
	}
}

func writePersistenceError(w *captureWriter) {
	w.status = 0
	w.ordered = false
	w.buf.Reset()
	w.h.Del("Location")
	w.h.Del("Content-Length")
	writeError(w, &apierr.Error{Type: "io_exception", Status: http.StatusServiceUnavailable,
		Reason: "Storage journal is unavailable"})
}

// durableRequest matches the operation segment, so document, alias and script
// IDs that share names with read APIs still go through the journal.
func durableRequest(r *http.Request) bool {
	if r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return false
	}
	first, rest, _ := strings.Cut(strings.Trim(r.URL.EscapedPath(), "/"), "/")
	second, _, _ := strings.Cut(rest, "/")
	first, _ = url.PathUnescape(first)
	second, _ = url.PathUnescape(second)
	op := first
	if !strings.HasPrefix(first, "_") || first == "_all" {
		op = second
	}
	if r.Method == http.MethodGet {
		return op == "_forcemerge"
	}
	if first == "_search" && second == "pipeline" {
		return true
	}
	switch op {
	case "_search", "_msearch", "_count", "_analyze", "_mget", "_explain",
		"_field_caps", "_validate", "_termvectors", "_mtermvectors", "_rank_eval",
		"_render", "_refresh", "_cache", "_search_shards", "_tasks":
		return false
	}
	return true
}

// runTaskRequest journals each background operation before it reports completion.
func (s *Server) runTaskRequest(w *captureWriter, r *http.Request) {
	if s.persist != nil && s.persist.Failure() != nil {
		writePersistenceError(w)
		return
	}
	s.route(w, r)
	if s.persist != nil && s.persist.Persist() != nil {
		writePersistenceError(w)
	}
}
