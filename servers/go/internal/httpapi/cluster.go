package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"slopensearch/internal/apierr"
	"slopensearch/internal/cluster"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

var healthKnownParams = map[string]bool{
	"level": true, "wait_for_status": true, "wait_for_active_shards": true,
	"wait_for_nodes": true, "wait_for_events": true, "wait_for_no_relocating_shards": true,
	"wait_for_no_initializing_shards": true, "timeout": true, "cluster_manager_timeout": true,
	"master_timeout": true, "local": true, "human": true, "expand_wildcards": true,
	"ignore_unavailable": true, "allow_no_indices": true, "filter_path": true,
	"pretty": true, "format": true, "error_trace": true,
	"ensure_node_weighed_in": true,
}

type shardHealth struct {
	Status        string
	PrimaryActive bool
	ActiveShards  int
	Relocating    int
	Initializing  int
	Unassigned    int
}

type indexHealth struct {
	Status        string
	NumShards     int
	NumReplicas   int
	ActivePrimary int
	Active        int
	Unassigned    int
	Shards        []shardHealth
}

func computeIndexHealth(idx *model.Index, dataNodes int) indexHealth {
	if dataNodes < 1 {
		dataNodes = 1
	}
	h := indexHealth{NumShards: idx.NumShards(), NumReplicas: idx.NumReplicas(), Status: "green"}
	if idx.Closed {
		h.Shards = nil
		return h
	}
	assignedReplicas := h.NumReplicas
	if assignedReplicas > dataNodes-1 {
		assignedReplicas = dataNodes - 1
	}
	unassignedPerShard := h.NumReplicas - assignedReplicas
	h.ActivePrimary = h.NumShards
	h.Active = h.NumShards * (1 + assignedReplicas)
	h.Unassigned = h.NumShards * unassignedPerShard
	if h.Unassigned > 0 {
		h.Status = "yellow"
	}
	for i := 0; i < h.NumShards; i++ {
		sh := shardHealth{Status: "green", PrimaryActive: true, ActiveShards: 1 + assignedReplicas}
		if unassignedPerShard > 0 {
			sh.Status = "yellow"
			sh.Unassigned = unassignedPerShard
		}
		h.Shards = append(h.Shards, sh)
	}
	return h
}

func (s *Server) docWriteShards(idx *model.Index) map[string]any {
	return s.docWriteShardsAlloc(idx, 0)
}

func (s *Server) refreshShardCounts(idx *model.Index) (total, successful int) {
	snap := s.clusterSnapshot()
	if !snap.MultiNode {
		return idx.NumShards(), idx.NumShards()
	}
	alloc := s.indexAllocation(idx)
	for _, copies := range alloc.Shards {
		for _, c := range copies {
			total++
			if c.State == "STARTED" {
				successful++
			}
		}
	}
	return total, successful
}

func worstStatus(a, b string) string {
	rank := map[string]int{"green": 0, "yellow": 1, "red": 2}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request, indexSpec string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET")
		return
	}
	if err := validateKnownParams(r, healthKnownParams, "/_cluster/health"); err != nil {
		writeError(w, err)
		return
	}
	if paramBool(r, "ensure_node_weighed_in") {
		if !paramBool(r, "local") {
			writeError(w, &apierr.Error{
				Type:   "action_request_validation_exception",
				Status: 400,
				Reason: "Validation Failed: 1: not a local request to ensure local node commissioned or weighed in;",
			})
			return
		}
		if s.isLocalNodeWeighedAway() {
			writeError(w, &apierr.Error{
				Type:   "node_weighed_away_exception",
				Status: 421,
				Reason: "local node is weighed away",
			})
			return
		}
	}
	q := r.URL.Query()
	if v := q.Get("wait_for_status"); v != "" {
		up := strings.ToUpper(v)
		if up != "GREEN" && up != "YELLOW" && up != "RED" {
			writeError(w, &apierr.Error{Type: "illegal_argument_exception",
				Reason: "No enum constant org.opensearch.cluster.health.ClusterHealthStatus." + up, Status: 400})
			return
		}
	}
	if v := q.Get("wait_for_active_shards"); v != "" && v != "all" {
		if n, err := strconv.Atoi(v); err != nil || n < 0 {
			writeError(w, &apierr.Error{Type: "illegal_argument_exception",
				Reason: "cannot parse ActiveShardCount[" + v + "]", Status: 400})
			return
		}
	}
	if v := q.Get("wait_for_events"); v != "" {
		valid := map[string]bool{"immediate": true, "urgent": true, "high": true, "normal": true, "low": true, "languid": true}
		if !valid[strings.ToLower(v)] {
			writeError(w, &apierr.Error{Type: "illegal_argument_exception",
				Reason: "No enum constant org.opensearch.common.Priority." + strings.ToUpper(v), Status: 400})
			return
		}
	}
	timeout, okTimeout := parseTimeout(q.Get("timeout"))
	if !okTimeout {
		writeError(w, &apierr.Error{Type: "illegal_argument_exception",
			Reason: "failed to parse [" + q.Get("timeout") + "]", Status: 400})
		return
	}
	_ = timeout

	level := q.Get("level")
	includeIndices := level == "indices" || level == "shards"
	missing := false
	var indices []*model.Index
	if indexSpec != "" {
		var err *apierr.Error
		indices, err = s.resolveIndices(indexSpec, resolveOpts{missing404: true, wildcardClosed: true, namedClosed: true})
		if err != nil {
			missing = true
			if q.Get("ignore_unavailable") == "true" || q.Get("allow_no_indices") == "true" {
				missing = false
				indices = nil
			}
		}
	} else {
		indices, _ = s.resolveIndices("*", resolveOpts{wildcardClosed: true})
	}

	status := "green"
	totalPrim, totalActive, totalUnassigned := 0, 0, 0
	if missing {
		status = "red"
	}
	perIndex := map[string]indexHealth{}
	for _, idx := range indices {
		h := s.computeIndexHealthAlloc(idx)
		perIndex[idx.Name] = h
		status = worstStatus(status, h.Status)
		totalPrim += h.ActivePrimary
		totalActive += h.Active
		totalUnassigned += h.Unassigned
	}

	timedOut := missing
	if !missing {
		if req := q.Get("wait_for_status"); req != "" {
			rank := map[string]int{"green": 0, "yellow": 1, "red": 2}
			if rank[status] > rank[strings.ToLower(req)] {
				timedOut = true
			}
		}
		if v := q.Get("wait_for_active_shards"); v != "" {
			if v == "all" {
				if totalUnassigned > 0 {
					timedOut = true
				}
			} else if n, _ := strconv.Atoi(v); n > totalActive {
				timedOut = true
			}
		}
	}
	snap := s.clusterSnapshot()
	isLocal := paramBool(r, "local")
	if snap.MultiNode {
		needNodes := q.Get("wait_for_nodes")
		if (!isLocal && snap.ManagerID == "") || (needNodes != "" && !waitForNodesSatisfied(needNodes, len(snap.Nodes))) {
			waitDur := 5 * time.Second
			if timeout > 0 && timeout < waitDur {
				waitDur = timeout
			}
			deadline := time.Now().Add(waitDur)
			for time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
				snap = s.clusterSnapshot()
				if (isLocal || snap.ManagerID != "") && (needNodes == "" || waitForNodesSatisfied(needNodes, len(snap.Nodes))) {
					break
				}
			}
		}
		if !isLocal && snap.ManagerID == "" {
			writeJSON(w, 503, map[string]any{
				"error": map[string]any{
					"root_cause": []any{map[string]any{"type": "cluster_manager_not_discovered_exception", "reason": nil}},
					"type":       "cluster_manager_not_discovered_exception",
					"reason":     nil,
				},
				"status": 503,
			})
			return
		}
		if isLocal && snap.ManagerID == "" {
			status = "red"
		}
	}
	if !timedOut {
		if v := q.Get("wait_for_nodes"); v != "" {
			if !waitForNodesSatisfied(v, len(snap.Nodes)) {
				timedOut = true
			}
		}
	}

	total := totalActive + totalUnassigned
	pct := 100.0
	if total > 0 {
		pct = float64(totalActive) / float64(total) * 100
	}
	discovered := snap.ManagerID != ""

	body := map[string]any{
		"cluster_name":                     snap.ClusterName,
		"status":                           status,
		"timed_out":                        timedOut,
		"number_of_nodes":                  len(snap.Nodes),
		"number_of_data_nodes":             snap.DataNodeCount(),
		"discovered_master":                discovered,
		"discovered_cluster_manager":       discovered,
		"active_primary_shards":            totalPrim,
		"active_shards":                    totalActive,
		"relocating_shards":                0,
		"initializing_shards":              0,
		"unassigned_shards":                totalUnassigned,
		"delayed_unassigned_shards":        0,
		"number_of_pending_tasks":          0,
		"number_of_in_flight_fetch":        0,
		"task_max_waiting_in_queue_millis": 0,
		"active_shards_percent_as_number":  json.Number(strconv.FormatFloat(pct, 'f', 1, 64)),
	}
	if paramBool(r, "human") {
		body["task_max_waiting_in_queue"] = "0s"
	}
	if includeIndices {
		out := map[string]any{}
		for name, h := range perIndex {
			entry := map[string]any{
				"status":                h.Status,
				"number_of_shards":      h.NumShards,
				"number_of_replicas":    h.NumReplicas,
				"active_primary_shards": h.ActivePrimary,
				"active_shards":         h.Active,
				"relocating_shards":     0,
				"initializing_shards":   0,
				"unassigned_shards":     h.Unassigned,
			}
			if level == "shards" {
				shards := map[string]any{}
				for i, sh := range h.Shards {
					shards[strconv.Itoa(i)] = map[string]any{
						"status":              sh.Status,
						"primary_active":      sh.PrimaryActive,
						"active_shards":       sh.ActiveShards,
						"relocating_shards":   sh.Relocating,
						"initializing_shards": sh.Initializing,
						"unassigned_shards":   sh.Unassigned,
					}
				}
				entry["shards"] = shards
			}
			out[name] = entry
		}
		body["indices"] = out
	}
	code := 200
	if timedOut {
		code = 408
	}
	writeJSON(w, code, body)
}

func waitForNodesSatisfied(expr string, nodes int) bool {
	expr = strings.TrimSpace(expr)
	if strings.HasPrefix(expr, ">=") {
		n, err := strconv.Atoi(strings.TrimPrefix(expr, ">="))
		return err == nil && nodes >= n
	}
	if strings.HasPrefix(expr, "<=") {
		n, err := strconv.Atoi(strings.TrimPrefix(expr, "<="))
		return err == nil && nodes <= n
	}
	for _, prefix := range []string{"le(", "ge(", "lt(", "gt("} {
		if strings.HasPrefix(expr, prefix) && strings.HasSuffix(expr, ")") {
			n, err := strconv.Atoi(expr[len(prefix) : len(expr)-1])
			if err != nil {
				return false
			}
			switch prefix {
			case "le(":
				return nodes <= n
			case "ge(":
				return nodes >= n
			case "lt(":
				return nodes < n
			case "gt(":
				return nodes > n
			}
		}
	}
	n, err := strconv.Atoi(expr)
	return err == nil && nodes == n
}

// -------------------------------------------------------------------- state

func (s *Server) stateNodes() map[string]any {
	snap := s.clusterSnapshot()
	out := make(map[string]any, len(snap.Nodes))
	for _, n := range snap.Nodes {
		attrs := nodeAttributes()
		for k, v := range n.Attrs {
			attrs[k] = v
		}
		taddr := n.TransportAddr
		if taddr == "" {
			taddr = nodeTransport
		}
		out[n.ID] = map[string]any{
			"name":              n.Name,
			"ephemeral_id":      nodeEphemeral,
			"transport_address": taddr,
			"attributes":        attrs,
			"roles":             n.Roles,
			"version":           model.NodeVersion,
		}
	}
	return out
}

func (s *Server) handleClusterState(w http.ResponseWriter, r *http.Request, metrics, indexSpec string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET")
		return
	}
	requested := map[string]bool{}
	if metrics == "" {
		metrics = "_all"
	}
	if metrics == "_all" {
		for _, m := range []string{"version", "master_node", "cluster_manager_node", "nodes", "metadata", "routing_table", "routing_nodes", "blocks"} {
			requested[m] = true
		}
	} else {
		for _, m := range strings.Split(metrics, ",") {
			requested[m] = true
		}
	}
	if requested["master_node"] {
		w.Header().Set("Warning", `299 OpenSearch-3.9.0-00000000 "[cluster_manager_node] is deprecated"`)
	}
	snap := s.clusterSnapshot()
	body := map[string]any{
		"cluster_name": snap.ClusterName,
		"cluster_uuid": snap.ClusterUUID,
	}
	if requested["version"] {
		body["version"] = s.StateVersion
		body["state_uuid"] = stateUUIDConst
	}
	if requested["master_node"] {
		body["master_node"] = snap.ManagerID
	}
	if requested["cluster_manager_node"] {
		body["cluster_manager_node"] = snap.ManagerID
	}
	if requested["nodes"] {
		body["nodes"] = s.stateNodes()
	}
	var indices []*model.Index
	if indexSpec != "" {
		indices, _ = s.resolveIndices(indexSpec, resolveOpts{namedClosed: true, wildcardClosed: true})
	} else {
		indices, _ = s.resolveIndices("*", resolveOpts{wildcardClosed: true})
	}
	if requested["metadata"] {
		body["metadata"] = s.buildStateMetadata(indices)
	}
	if requested["routing_table"] {
		body["routing_table"] = s.buildRoutingTable(indices)
	}
	if requested["routing_nodes"] {
		body["routing_nodes"] = s.buildRoutingNodes(indices)
	}
	if requested["blocks"] {
		body["blocks"] = s.buildBlocks(indices)
	}
	writeJSON(w, 200, body)
}

func settingsString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case float64:
		return jsonv.FormatNumber(t)
	case bool:
		if t {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprintf("%v", v)
	}
}

func (s *Server) buildStateMetadata(indices []*model.Index) map[string]any {
	idxMap := map[string]any{}
	for _, idx := range indices {
		state := "open"
		if idx.Closed {
			state = "close"
		}
		aliases := map[string]any{}
		for name, def := range idx.Aliases {
			entry := map[string]any{}
			for k, v := range def {
				entry[k] = v
			}
			aliases[name] = entry
		}
		primTerms := map[string]any{}
		for i := 0; i < idx.NumShards(); i++ {
			primTerms[strconv.Itoa(i)] = idx.ShardPrimaryTerm(i)
		}
		idxMap[idx.Name] = map[string]any{
			"version":            1,
			"mapping_version":    idx.MappingVersion,
			"settings_version":   1,
			"aliases_version":    1,
			"routing_num_shards": 1,
			"state":              state,
			"settings":           indexSettingsForMetadata(idx),
			"mappings":           mappingsForMetadata(idx),
			"aliases":            aliases,
			"primary_terms":      primTerms,
		}
	}
	snap := s.clusterSnapshot()
	excl := make([]any, 0, len(snap.VotingConfigExclusions))
	for _, e := range snap.VotingConfigExclusions {
		excl = append(excl, map[string]any{"node_id": e.NodeID, "node_name": e.NodeName})
	}
	meta := map[string]any{
		"cluster_uuid": snap.ClusterUUID,
		"cluster_coordination": map[string]any{
			"term":                     snap.Term,
			"last_committed_config":    snap.LastCommittedConfig,
			"last_accepted_config":     snap.LastAcceptedConfig,
			"voting_config_exclusions": excl,
		},
		"templates": map[string]any{},
		"indices":   idxMap,
	}
	if s.weightedInit && len(s.weightedWeights) > 0 && s.weightedAttr != "" {
		wcopy := make(map[string]any, len(s.weightedWeights))
		for k, v := range s.weightedWeights {
			wcopy[k] = v
		}
		meta["weighted_shard_routing"] = map[string]any{
			"awareness": map[string]any{s.weightedAttr: wcopy},
			"_version":  s.weightedVersion,
		}
	}
	if s.decomAttr != "" && s.decomValue != "" && s.decomStatus != "" {
		meta["decommissionedAttribute"] = map[string]any{
			"awareness": map[string]any{s.decomAttr: s.decomValue},
			"status":    strings.ToLower(s.decomStatus),
			"requestID": s.decomReqID,
		}
	}
	return meta
}

func indexSettingsForMetadata(idx *model.Index) map[string]any {
	inner := map[string]any{
		"number_of_shards":   settingsString(idx.NumShards()),
		"number_of_replicas": settingsString(idx.NumReplicas()),
		"provided_name":      idx.Name,
		"creation_date":      settingsString(idx.CreationDate),
		"uuid":               idx.UUID,
		"version":            map[string]any{"created": "137307827"},
	}
	if idx.Settings != nil {
		for k, v := range idx.Settings {
			flat := k
			if m, ok := v.(map[string]any); ok && k != "index" {
				for k2, v2 := range m {
					inner[k2] = settingsString(v2)
				}
				continue
			}
			key := strings.TrimPrefix(flat, "index.")
			if key != "index" {
				inner[key] = settingsString(v)
			}
		}
	}
	return map[string]any{"index": inner}
}

func mappingsForMetadata(idx *model.Index) map[string]any {
	props := map[string]any{}
	if m, ok := idx.Mappings["properties"].(map[string]any); ok {
		props = m
	}
	return map[string]any{"_doc": map[string]any{"properties": props}}
}

func (s *Server) buildRoutingTable(indices []*model.Index) map[string]any {
	idxMap := map[string]any{}
	for _, idx := range indices {
		shards := map[string]any{}
		if !idx.Closed {
			alloc := s.indexAllocation(idx)
			for i := 0; i < idx.NumShards(); i++ {
				copies := []any{}
				for _, c := range alloc.Shards[i] {
					if c.State == "STARTED" {
						copies = append(copies, map[string]any{
							"index":           idx.Name,
							"shard":           i,
							"primary":         c.Primary,
							"state":           "STARTED",
							"node":            c.NodeID,
							"allocation_id":   map[string]any{"id": c.NodeID},
							"recovery_source": map[string]any{"type": "PEER"},
							"unassigned_info": nil,
						})
					} else {
						reason := c.UnassignedReason
						if reason == "" {
							reason = "INDEX_CREATED"
						}
						copies = append(copies, map[string]any{
							"index":           idx.Name,
							"shard":           i,
							"primary":         c.Primary,
							"state":           "UNASSIGNED",
							"node":            nil,
							"allocation_id":   map[string]any{"id": ""},
							"recovery_source": map[string]any{"type": "PEER"},
							"unassigned_info": map[string]any{
								"reason":                 reason,
								"at":                     time.UnixMilli(idx.CreationDate).UTC().Format("2006-01-02T15:04:05.000Z"),
								"last_allocation_status": "no_valid_shard_copy",
							},
						})
					}
				}
				shards[strconv.Itoa(i)] = copies
			}
		}
		idxMap[idx.Name] = map[string]any{"shards": shards}
	}
	return map[string]any{"indices": idxMap}
}

func (s *Server) buildRoutingNodes(indices []*model.Index) map[string]any {
	byNode := map[string][]any{}
	snap := s.clusterSnapshot()
	for _, n := range snap.Nodes {
		byNode[n.ID] = []any{}
	}
	unassigned := []any{}
	for _, idx := range indices {
		if idx.Closed {
			continue
		}
		alloc := s.indexAllocation(idx)
		for i := 0; i < idx.NumShards(); i++ {
			for _, c := range alloc.Shards[i] {
				if c.State == "STARTED" {
					byNode[c.NodeID] = append(byNode[c.NodeID], map[string]any{
						"index": idx.Name, "shard": i, "primary": c.Primary, "state": "STARTED", "node": c.NodeID,
					})
				} else {
					unassigned = append(unassigned, map[string]any{
						"index": idx.Name, "shard": i, "primary": c.Primary, "state": "UNASSIGNED", "node": nil,
					})
				}
			}
		}
	}
	nodesOut := map[string]any{}
	for nid, list := range byNode {
		nodesOut[nid] = list
	}
	return map[string]any{
		"nodes":      nodesOut,
		"unassigned": unassigned,
	}
}

func (s *Server) buildBlocks(indices []*model.Index) map[string]any {
	blocks := map[string]any{}
	for _, idx := range indices {
		if idx.Closed {
			blocks[idx.Name] = map[string]any{
				"4": map[string]any{
					"description": "index closed",
					"retryable":   false,
					"levels":      []any{"read", "write"},
				},
			}
		}
	}
	return map[string]any{"indices": blocks}
}

// -------------------------------------------------------------------- stats

func (s *Server) handleClusterStats(w http.ResponseWriter, r *http.Request, nodeSpec string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET")
		return
	}
	defer s.lockAllIndicesRead()()
	indices, _ := s.resolveIndices("*", resolveOpts{wildcardClosed: true})
	open := 0
	fieldTypes := map[string][2]int{}
	docCount := 0
	var createdAt int64 = nowMillis()
	for _, idx := range indices {
		if idx.Closed {
			continue
		}
		open++
		docCount += len(idx.Docs)
		mapping.EnsureFieldTypes(idx)
		for _, ft := range idx.FieldTypes {
			entry := fieldTypes[ft]
			entry[0]++
			fieldTypes[ft] = entry
		}
		for _, v := range idx.Mappings {
			_ = v
		}
		if idx.CreationDate > 0 && idx.CreationDate < createdAt {
			createdAt = idx.CreationDate
		}
	}
	var ftList []any
	for name, counts := range fieldTypes {
		ftList = append(ftList, map[string]any{
			"name": name, "count": counts[0], "index_count": 1,
		})
	}
	sortAnyByKey(ftList, "name")
	status := "green"
	if open == 0 {
		status = "green"
	}
	_ = createdAt
	body := map[string]any{
		"_nodes":       map[string]any{"total": 1, "successful": 1, "failed": 0},
		"cluster_name": model.ClusterName,
		"cluster_uuid": model.ClusterUUID,
		"timestamp":    nowMillis(),
		"status":       status,
		"indices": map[string]any{
			"count": open,
			"shards": map[string]any{
				"total":       open,
				"primaries":   open,
				"replication": 0.0,
				"index":       map[string]any{"shards": map[string]any{"min": open, "max": open, "avg": float64Ptr(open)}},
			},
			"docs":        map[string]any{"count": docCount, "deleted": 0},
			"store":       map[string]any{"size_in_bytes": 0, "reserved_in_bytes": 0},
			"fielddata":   map[string]any{"memory_size_in_bytes": 0, "evictions": 0},
			"query_cache": map[string]any{"memory_size_in_bytes": 0, "total_count": 0, "hit_count": 0, "miss_count": 0, "cache_size": 0, "cache_count": 0, "evictions": 0},
			"completion":  map[string]any{"size_in_bytes": 0},
			"segments":    map[string]any{"count": open, "memory_in_bytes": 0, "terms_memory_in_bytes": 0, "stored_fields_memory_in_bytes": 0, "term_vectors_memory_in_bytes": 0, "norms_memory_in_bytes": 0, "points_memory_in_bytes": 0, "doc_values_memory_in_bytes": 0, "index_writer_memory_in_bytes": 0, "version_map_memory_in_bytes": 0, "fixed_bit_set_memory_in_bytes": 0},
			"mappings":    map[string]any{"field_types": ftList},
			"analysis":    map[string]any{"char_filter_types": []any{}, "tokenizer_types": []any{}, "filter_types": []any{}, "analyzer_types": []any{}, "built_in_char_filters": []any{}, "built_in_tokenizers": []any{}, "built_in_filters": []any{}, "built_in_analyzers": []any{}},
		},
		"nodes": map[string]any{
			"count":    map[string]any{"total": 1, "data": 1, "cluster_manager": 1, "ingest": 1},
			"versions": []any{model.NodeVersion},
			"os":       map[string]any{"available_processors": int64(8), "allocated_processors": int64(8), "names": []any{}, "pretty_names": []any{}, "mem": map[string]any{"total_in_bytes": int64(1)}},
			"process":  map[string]any{"cpu": map[string]any{"percent": 0}, "open_file_descriptors": map[string]any{"min": 0, "max": 0, "avg": 0.0}},
			"jvm":      map[string]any{"max_uptime_in_millis": int64(1), "versions": []any{}, "mem": map[string]any{"heap_used_in_bytes": int64(1), "heap_max_in_bytes": int64(1)}, "threads": int64(1)},
			"fs":       map[string]any{"total_in_bytes": int64(1), "free_in_bytes": int64(1), "available_in_bytes": int64(1)},
			"plugins":  []any{},
		},
	}
	writeJSON(w, 200, body)
}

func float64Ptr(v int) float64 { return float64(v) }

func sortAnyByKey(list []any, key string) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0; j-- {
			a, _ := list[j-1].(map[string]any)[key].(string)
			b, _ := list[j].(map[string]any)[key].(string)
			if b < a {
				list[j], list[j-1] = list[j-1], list[j]
			}
		}
	}
}

// ---------------------------------------------------------- cluster settings

var clusterSettingValidators = map[string]func(any) (string, *apierr.Error){
	"cluster.max_shards_per_node": func(v any) (string, *apierr.Error) {
		s := settingsString(v)
		if _, err := strconv.Atoi(s); err != nil {
			return "", &apierr.Error{Type: "illegal_argument_exception",
				Reason: "Failed to parse value [" + s + "] for setting [cluster.max_shards_per_node]", Status: 400}
		}
		return s, nil
	},
	"cluster.routing.allocation.enable": func(v any) (string, *apierr.Error) {
		s := settingsString(v)
		valid := map[string]bool{"all": true, "primaries": true, "new_primaries": true, "none": true}
		if !valid[s] {
			return "", &apierr.Error{Type: "illegal_argument_exception",
				Reason: "Illegal allocation.enable value [" + strings.ToUpper(s) + "]", Status: 400}
		}
		return s, nil
	},
}

var clusterSettingPrefixes = []string{"cluster.", "indices.", "index.", "search.", "discovery.", "node.", "action.", "gateway.", "http.", "transport.", "thread_pool.", "path.", "bootstrap.", "script.", "snapshot.", "repositories.", "ingest.", "plugins."}

var clusterSettingExact = map[string]bool{
	"cluster.name": true, "discovery.type": true, "node.name": true, "node.roles": true,
	"search.max_open_scroll_context": true, "indices.query.bool.max_clause_count": true,
	"search.max_keep_alive": true, "indices.recovery.max_bytes_per_sec": true,
	"cluster.max_shards_per_node": true, "cluster.routing.allocation.enable": true,
}

var knownClusterSubPrefixes = []string{
	"cluster.routing.", "cluster.blocks.", "cluster.indices.", "cluster.remote.",
	"cluster.metadata.", "cluster.decommission.", "cluster.persistent.",
	"cluster.search.", "cluster.fault_detection.", "cluster.election.",
	"cluster.follower_lag.", "cluster.no_cluster_manager_block", "cluster.no_master_block",
	"cluster.auto_shrink_voting_configuration",
}

func isKnownClusterSetting(key string) bool {
	if clusterSettingExact[key] {
		return true
	}
	if strings.HasPrefix(key, "index.") {
		return false
	}
	if strings.HasPrefix(key, "cluster.") {
		for _, p := range knownClusterSubPrefixes {
			if strings.HasPrefix(key, p) {
				return true
			}
		}
		return false
	}
	for _, p := range clusterSettingPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

var clusterDefaults = map[string]any{
	"script.painless.regex.enabled":       "limited",
	"script.painless.regex.limit-factor":  "6",
	"cluster.name":                        model.ClusterName,
	"discovery.type":                      "single-node",
	"search.max_open_scroll_context":      "500",
	"indices.query.bool.max_clause_count": "1024",
	"search.max_keep_alive":               "24h",
	"node.roles":                          []any{"ingest", "remote_cluster_client", "data", "cluster_manager"},
	"cluster.max_shards_per_node":         "1000",
}

func clusterDefaultsFor() map[string]any {
	d := map[string]any{}
	for k, v := range clusterDefaults {
		d[k] = v
	}
	d["node.name"] = model.NodeName
	return d
}

func flattenMap(prefix string, v any, out map[string]any) {
	if m, ok := v.(map[string]any); ok {
		for k, val := range m {
			flattenMap(prefix+k+".", val, out)
		}
		return
	}
	out[strings.TrimSuffix(prefix, ".")] = v
}

func nestFlat(flat map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range flat {
		parts := strings.Split(k, ".")
		cur := out
		for i, p := range parts {
			if i == len(parts)-1 {
				cur[p] = v
				break
			}
			next, ok := cur[p].(map[string]any)
			if !ok {
				next = map[string]any{}
				cur[p] = next
			}
			cur = next
		}
	}
	return out
}

func (s *Server) handleClusterSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		flat := paramBool(r, "flat_settings")
		includeDefaults := paramBool(r, "include_defaults")
		s.mu.RLock()
		defer s.mu.RUnlock()
		body := map[string]any{}
		if flat {
			body["persistent"] = flatCopy(s.ClusterPersistent)
			body["transient"] = flatCopy(s.ClusterTransient)
		} else {
			body["persistent"] = nestFlat(flatCopy(s.ClusterPersistent))
			body["transient"] = nestFlat(flatCopy(s.ClusterTransient))
		}
		if includeDefaults {
			defs := clusterDefaultsFor()
			for k := range s.ClusterPersistent {
				delete(defs, k)
			}
			for k := range s.ClusterTransient {
				delete(defs, k)
			}
			if flat {
				body["defaults"] = defs
			} else {
				body["defaults"] = nestFlat(defs)
			}
		}
		writeJSON(w, 200, body)
	case http.MethodPut:
		s.handleClusterSettingsPut(w, r)
	default:
		methodNotAllowed(w, r, "PUT,GET")
	}
}

func flatCopy(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (s *Server) handleClusterSettingsPut(w http.ResponseWriter, r *http.Request) {
	body, apiErr := readBodyJSON(w, r)
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	flat := paramBool(r, "flat_settings")
	apply := func(scope string, raw any, store map[string]any) (map[string]any, *apierr.Error) {
		updated := map[string]any{}
		rawMap, ok := raw.(map[string]any)
		if !ok {
			return updated, nil
		}
		candidates := map[string]any{}
		flattenMap("", rawMap, candidates)
		if rerr := s.validateRemoteClusterSettings(candidates, store); rerr != nil {
			return nil, rerr
		}
		for key, val := range candidates {
			if val == nil {
				deleteWildcardClusterSettings(store, key)
				continue
			}
			if !isKnownClusterSetting(key) {
				return nil, &apierr.Error{Type: "settings_exception",
					Reason: scope + " setting [" + key + "], not recognized", Status: 400}
			}
			if strings.HasPrefix(key, "cluster.remote.") && strings.HasSuffix(key, ".seeds") {
				store[key] = parseStringSliceSetting(val)
				continue
			}
			strVal := settingsString(val)
			if validator, ok := clusterSettingValidators[key]; ok {
				validated, verr := validator(val)
				if verr != nil {
					return nil, verr
				}
				strVal = validated
			}
			store[key] = strVal
		}
		return updated, nil
	}
	var persistentRaw, transientRaw any
	if v, ok := body["persistent"]; ok {
		persistentRaw = v
	}
	if v, ok := body["transient"]; ok {
		transientRaw = v
	}
	hasSettings := false
	for _, raw := range []any{persistentRaw, transientRaw} {
		if m, ok := raw.(map[string]any); ok && len(m) > 0 {
			hasSettings = true
		}
	}
	if !hasSettings {
		writeError(w, &apierr.Error{Type: "action_request_validation_exception",
			Reason: "Validation Failed: 1: no settings to update;", Status: 400})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	oldEnable := s.clusterAllocationEnable()
	// Snapshot current allocations before tightening cluster.routing.allocation.enable
	// so already-started shards stay started until cancelled or removed.
	var preAlloc map[string]cluster.IndexAllocation
	if oldEnable == "all" {
		preAlloc = make(map[string]cluster.IndexAllocation, len(s.Indices))
		for _, idx := range s.Indices {
			if !idx.Closed {
				preAlloc[idx.Name] = s.indexAllocation(idx)
			}
		}
	}
	if _, err := apply("persistent", persistentRaw, s.ClusterPersistent); err != nil {
		writeError(w, err)
		return
	}
	if _, err := apply("transient", transientRaw, s.ClusterTransient); err != nil {
		writeError(w, err)
		return
	}
	newEnable := s.clusterAllocationEnable()
	if oldEnable == "all" && newEnable != "all" {
		if s.allocOverrides == nil {
			s.allocOverrides = map[string]map[int]*cluster.AllocationOverride{}
		}
		for name, alloc := range preAlloc {
			if s.allocOverrides[name] == nil {
				s.allocOverrides[name] = map[int]*cluster.AllocationOverride{}
			}
			for sh, copies := range alloc.Shards {
				ov := s.allocOverrides[name][sh]
				if ov == nil {
					ov = &cluster.AllocationOverride{}
					s.allocOverrides[name][sh] = ov
				}
				var reps []string
				for _, c := range copies {
					if c.State == "STARTED" && c.NodeID != "" {
						if c.Primary && ov.PrimaryNode == "" {
							ov.PrimaryNode = c.NodeID
						} else if !c.Primary {
							reps = append(reps, c.NodeID)
						}
					}
				}
				if len(reps) > 0 && len(ov.ReplicaNodes) == 0 {
					ov.ReplicaNodes = reps
				}
			}
		}
	}
	if newEnable == "all" && s.allocOverrides != nil {
		for _, m := range s.allocOverrides {
			for _, ov := range m {
				ov.CancelledReplicas = 0
				ov.CancelReason = ""
			}
		}
	}
	s.bumpState()
	resp := map[string]any{"acknowledged": true}
	if flat {
		resp["persistent"] = flatCopy(s.ClusterPersistent)
		resp["transient"] = flatCopy(s.ClusterTransient)
	} else {
		resp["persistent"] = nestFlat(flatCopy(s.ClusterPersistent))
		resp["transient"] = nestFlat(flatCopy(s.ClusterTransient))
	}
	writeJSON(w, 200, resp)
}

func (s *Server) handleAllocationExplain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w, r, "GET,POST")
		return
	}
	body := map[string]any{}
	if r.ContentLength > 0 {
		raw, apiErr := readAllBody(r)
		if apiErr == nil {
			if err := jsonv.Unmarshal(raw, &body); err != nil {
				writeError(w, &apierr.Error{Type: "x_content_parse_exception", Reason: err.Error(), Status: 400})
				return
			}
		}
	}
	for k := range body {
		if k != "index" && k != "shard" && k != "primary" && k != "current_node" && k != "include_yes_decisions" && k != "include_disk_info" {
			writeError(w, &apierr.Error{Type: "x_content_parse_exception",
				Reason: fmt.Sprintf("[1:2] [cluster/allocation/explain] unknown field [%s]", k), Status: 400})
			return
		}
	}
	defer s.lockAllIndicesRead()()

	indexName, _ := body["index"].(string)
	var shardNum int = -1
	var primary bool
	hasShard := false
	if v, ok := body["shard"]; ok {
		if f, ok := jsonv.ToFloat(v); ok {
			shardNum = int(f)
		}
		hasShard = true
	}
	if v, ok := body["primary"]; ok {
		primary, _ = v.(bool)
	}
	if indexName == "" {
		for _, name := range sortedIndexNames(s) {
			idx := s.Indices[name]
			if idx.Closed {
				continue
			}
			alloc := s.indexAllocation(idx)
			found := false
			for sIdx, copies := range alloc.Shards {
				for _, c := range copies {
					if c.State == "UNASSIGNED" {
						indexName = idx.Name
						shardNum = sIdx
						primary = c.Primary
						hasShard = true
						found = true
						break
					}
				}
				if found {
					break
				}
			}
			if found {
				break
			}
		}
		if indexName == "" {
			writeError(w, &apierr.Error{Type: "illegal_argument_exception",
				Reason: "unable to find any unassigned shards to explain", Status: 400})
			return
		}
	}
	idx, ok := s.Indices[indexName]
	if !ok {
		writeError(w, apierr.IndexNotFound(indexName))
		return
	}
	if !hasShard || shardNum < 0 {
		writeError(w, &apierr.Error{Type: "action_request_validation_exception",
			Reason: "Validation Failed: 1: shard must be specified;2: primary must be specified;", Status: 400})
		return
	}
	if shardNum >= idx.NumShards() {
		writeError(w, &apierr.Error{Type: "shard_not_found_exception",
			Reason: "no shard with id [" + strconv.Itoa(shardNum) + "]", Status: 404, Extra: strconv.Itoa(shardNum)})
		return
	}
	snap := s.clusterSnapshot()
	if snap.MultiNode {
		alloc := s.indexAllocation(idx)
		cfg := s.indexAllocationSettings(idx)
		writeJSON(w, 200, cluster.ExplainUnassigned(snap, alloc, shardNum, primary, cfg))
		return
	}
	h := computeIndexHealth(idx, s.clusterSnapshot().DataNodeCount())
	if !primary && h.Unassigned == 0 || primary && idx.NumReplicas() == 0 && false {
	}
	if primary {
		writeJSON(w, 200, map[string]any{
			"index":                       idx.Name,
			"shard":                       shardNum,
			"primary":                     true,
			"current_state":               "started",
			"current_node":                map[string]any{"id": model.NodeID, "name": model.NodeName, "ephemeral_id": nodeEphemeral, "transport_address": nodeTransport, "attributes": nodeAttributes()},
			"can_remain_on_current_node":  "yes",
			"can_rebalance_cluster":       "yes",
			"can_rebalance_to_other_node": "no",
			"rebalance_explanation":       "no attempt to rebalance",
			"can_allocate":                "no",
			"allocate_explanation":        "the shard is already allocated",
		})
		return
	}
	writeJSON(w, 200, map[string]any{
		"index":         idx.Name,
		"shard":         shardNum,
		"primary":       false,
		"current_state": "unassigned",
		"unassigned_info": map[string]any{
			"reason":                 "INDEX_CREATED",
			"at":                     time.UnixMilli(idx.CreationDate).UTC().Format("2006-01-02T15:04:05.000Z"),
			"last_allocation_status": "no_valid_shard_copy",
		},
		"can_allocate":         "no",
		"allocate_explanation": "cannot allocate because a previous copy of the primary shard existed but can no longer be found on the nodes in the cluster",
		"node_allocation_decisions": []any{
			map[string]any{
				"node_id":           model.NodeID,
				"node_name":         model.NodeName,
				"transport_address": nodeTransport,
				"node_attributes":   nodeAttributes(),
				"node_decision":     "no",
				"weight_ranking":    1,
				"deciders": []any{
					map[string]any{
						"decider":     "same_shard",
						"decision":    "NO",
						"explanation": "a copy of this shard is already allocated to this node [[%s][%d], node[%s], [P], s[STARTED]]",
					},
				},
			},
		},
	})
}

func sortedIndexNames(s *Server) []string {
	names := make([]string, 0, len(s.Indices))
	for name := range s.Indices {
		names = append(names, name)
	}
	jsonv.SortStrings(names)
	return names
}

// --------------------------------------------------------------------- misc

func (s *Server) clusterSettingStr(key string) string {
	for _, src := range []map[string]any{s.ClusterTransient, s.ClusterPersistent} {
		if v, ok := src[key]; ok && v != nil {
			if str := settingsString(v); str != "" {
				return str
			}
		}
	}
	return ""
}

func countAggBuckets(v any) int {
	switch t := v.(type) {
	case map[string]any:
		n := 0
		for k, val := range t {
			if k == "buckets" {
				switch b := val.(type) {
				case []any:
					n += len(b)
					for _, item := range b {
						n += countAggBuckets(item)
					}
				case map[string]any:
					n += len(b)
					for _, item := range b {
						n += countAggBuckets(item)
					}
				}
			} else {
				n += countAggBuckets(val)
			}
		}
		return n
	case []any:
		n := 0
		for _, item := range t {
			n += countAggBuckets(item)
		}
		return n
	}
	return 0
}

func (s *Server) clusterMaxBuckets() int {
	if v := s.clusterSettingStr("search.max_buckets"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func (s *Server) autoCreateAllowed(name string) bool {
	v := strings.TrimSpace(s.clusterSettingStr("action.auto_create_index"))
	if v == "" || strings.EqualFold(v, "true") {
		return true
	}
	if strings.EqualFold(v, "false") {
		return false
	}
	return true
}

func (s *Server) handleVotingConfigExclusions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		q := r.URL.Query()
		nodeName := strings.TrimSpace(q.Get("node_name"))
		nodeNames := strings.TrimSpace(q.Get("node_names"))
		nodeIDs := strings.TrimSpace(q.Get("node_ids"))
		setCount := 0
		if nodeName != "" {
			setCount++
		}
		if nodeNames != "" {
			setCount++
		}
		if nodeIDs != "" {
			setCount++
		}
		if setCount != 1 {
			writeError(w, &apierr.Error{
				Type:   "illegal_argument_exception",
				Reason: "Please set node identifiers correctly. One and only one of [node_name], [node_names] and [node_ids] has to be set",
				Status: 400,
			})
			return
		}
		var names, ids []string
		if nodeName != "" {
			names = []string{nodeName}
		} else if nodeNames != "" {
			for _, p := range strings.Split(nodeNames, ",") {
				if p = strings.TrimSpace(p); p != "" {
					names = append(names, p)
				}
			}
		} else if nodeIDs != "" {
			for _, p := range strings.Split(nodeIDs, ",") {
				if p = strings.TrimSpace(p); p != "" {
					ids = append(ids, p)
				}
			}
		}
		s.cluster.AddVotingExclusions(names, ids)
		w.WriteHeader(200)
	case http.MethodDelete:
		known := map[string]bool{
			"wait_for_removal": true, "master_timeout": true, "cluster_manager_timeout": true,
			"pretty": true, "human": true, "error_trace": true, "filter_path": true,
		}
		if err := validateKnownParams(r, known, "/_cluster/voting_config_exclusions"); err != nil {
			writeError(w, err)
			return
		}
		waitForRemoval := true
		if v := strings.TrimSpace(r.URL.Query().Get("wait_for_removal")); strings.EqualFold(v, "false") {
			waitForRemoval = false
		}
		if !s.cluster.ClearVotingExclusions(waitForRemoval) {
			writeError(w, &apierr.Error{
				Type:   "timeout_exception",
				Reason: "timed out waiting for removal of nodes; if nodes should not be removed, set waitForRemoval to false.",
				Status: 504,
			})
			return
		}
		w.WriteHeader(200)
	default:
		methodNotAllowed(w, r, "POST,DELETE")
	}
}

func (s *Server) handlePendingTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET")
		return
	}
	writeJSON(w, 200, map[string]any{"tasks": []any{}})
}

func (s *Server) handleRemoteInfo(w http.ResponseWriter, r *http.Request) {
	s.handleRemoteInfoCCS(w, r)
}
