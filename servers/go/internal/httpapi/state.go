package httpapi

import (
	"math/rand/v2"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"slopensearch/internal/apierr"
	"slopensearch/internal/cluster"
	"slopensearch/internal/ingest"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/search"
	"slopensearch/internal/storage"
)

const versionCreated = "137307827"

// Server is the node: its cluster state, the locks guarding it and the
// request-scoped contexts (scroll, point in time).
type Server struct {
	// mu guards State except IngestPipelines (ingestMu) and Scripts (scriptsMu).
	mu sync.RWMutex
	model.State
	ingestMu      sync.RWMutex
	scriptsMu     sync.RWMutex
	scrolls       map[string]*scrollContext
	scrollMu      sync.Mutex
	scrollCounter int64
	pits          map[string]*pitContext
	pitMu         sync.Mutex
	pitCounter    int64
	persist        *storage.Store // nil in memory-only mode (SLOP_IN_MEMORY=true)
	ingest         *ingest.Engine
	breaker        *memoryBreaker
	cluster        *cluster.Manager
	allocOverrides  map[string]map[int]*cluster.AllocationOverride
	addedReplicas   map[string]bool
	lastAlloc       map[string]cluster.IndexAllocation
	weightedInit    bool
	weightedVersion int64
	weightedAttr    string
	weightedWeights map[string]float64
	decomAttr       string
	decomValue      string
	decomStatus     string
	decomReqID      string
}

// NewServer returns a node with an empty cluster state.
func NewServer() *Server {
	cm, _ := cluster.New(cluster.Config{
		ClusterName: model.ClusterName,
		NodeName:    model.NodeName,
		Roles:       []string{"cluster_manager", "data", "ingest", "remote_cluster_client"},
	})
	s := &Server{
		State:   model.NewState(),
		scrolls: map[string]*scrollContext{},
		pits:    map[string]*pitContext{},
		breaker: newMemoryBreaker(),
		cluster: cm,
	}
	s.ingest = ingest.NewEngine(&s.State, &s.ingestMu, ingestScripts{})
	search.Cluster = clusterLookup{s}
	return s
}

// SetCluster configures the server's cluster manager (single-node or multi-node).
func (s *Server) SetCluster(cm *cluster.Manager) {
	if cm != nil {
		s.cluster = cm
		cm.SetNodeCallbacks(s.onNodeLeft, s.onNodeJoined)
	}
}

func (s *Server) clusterSnapshot() cluster.Snapshot {
	return s.cluster.Snapshot()
}

// SetMemoryLimit overrides the memory limit used by the parent circuit breaker
// and node stats. Pass disabled=true to turn off circuit-breaker rejections.
func (s *Server) SetMemoryLimit(limitBytes uint64, disabled bool) {
	if s.breaker == nil {
		s.breaker = newMemoryBreaker()
	}
	s.breaker.configure(limitBytes, disabled)
}

func (s *Server) bumpState() { s.StateVersion++ }

func simpleRand() uint64 {
	return rand.Uint64()
}

func stringifyScalar(v any) any {
	switch t := v.(type) {
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	default:
		return v
	}
}

func mergeMappingForIndex(idx *model.Index, props, src map[string]any) *apierr.Error {
	changed := false
	if enabled, ok := idx.Mappings["enabled"].(bool); !ok || enabled {
		dyn := mapping.RootDynamicString(idx)
		if dyn != "false" && dyn != "false_allow_templates" {
			var err *apierr.Error
			changed, err = mergeMapping(idx, props, "", dyn, src)
			if err != nil {
				return err
			}
		}
	}
	if changed || (len(idx.FieldTypes) == 0 && len(props) > 0) {
		mapping.EnsureFieldTypes(idx)
	}
	return nil
}

func mergeMapping(idx *model.Index, props map[string]any, path, dyn string, src map[string]any) (bool, *apierr.Error) {
	if dyn == "false" {
		return false, nil
	}
	expanded, derr := mapping.ExpandDottedObject(src)
	if derr != nil {
		return false, derr
	}
	changed := false
	for rawK, v := range expanded {
		k := strings.TrimRight(rawK, ".")
		if k == "" {
			k = rawK
		}
		if mapping.IsMetadataField(k) {
			continue
		}
		childPath := k
		if path != "" {
			childPath = path + "." + k
		}
		existing, declared := props[k].(map[string]any)
		if !declared {
			def, matched, err := mapping.DynamicDefFor(idx, childPath, k, v)
			if err != nil {
				return changed, err
			}
			allow := true
			switch dyn {
			case "false", "strict":
				allow = false
			case "strict_allow_templates", "false_allow_templates":
				allow = matched
			}
			if !allow || def == nil {
				continue
			}
			props[k] = def
			changed = true
			continue
		}
		childDyn := dyn
		if d, ok := existing["dynamic"]; ok {
			childDyn = mapping.DynamicString(d)
		}
		if sub, ok := existing["properties"].(map[string]any); ok {
			switch t := v.(type) {
			case map[string]any:
				c, err := mergeMapping(idx, sub, childPath, childDyn, t)
				if c {
					changed = true
				}
				if err != nil {
					return changed, err
				}
			case []any:
				for _, e := range t {
					if m, ok := e.(map[string]any); ok {
						c, err := mergeMapping(idx, sub, childPath, childDyn, m)
						if c {
							changed = true
						}
						if err != nil {
							return changed, err
						}
					}
				}
			}
		}
	}
	return changed, nil
}

func httpPortNum() int {
	port := os.Getenv("PORT")
	if port == "" {
		port = "9200"
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return 9200
	}
	return n
}

// clusterLookup gives query evaluation access to other indices and stored
// scripts.
type clusterLookup struct{ s *Server }

func (c clusterLookup) Index(name string) (*model.Index, bool) {
	idx, ok := c.s.Indices[name]
	return idx, ok
}

func (c clusterLookup) LookupIndex(name string) (*model.Index, *apierr.Error) {
	if idx, ok := c.s.Indices[name]; ok {
		return idx, nil
	}
	// a lookup through an alias reads its one index; the alias's filter and
	// routing don't apply, and an alias of several indices is refused even
	// when one is its write index
	var found []string
	for _, idx := range c.s.Indices {
		if _, ok := idx.Aliases[name]; ok {
			found = append(found, idx.Name)
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return c.s.Indices[found[0]], nil
	}
	sort.Strings(found)
	return nil, apierr.BadRequest("alias [" + name + "] has more than one index associated with it [" +
		strings.Join(found, ", ") + "], can't execute a single index op")
}

func (c clusterLookup) StoredScript(id string) (map[string]any, bool) {
	c.s.scriptsMu.RLock()
	defer c.s.scriptsMu.RUnlock()
	sc, ok := c.s.Scripts[id]
	return sc, ok
}
