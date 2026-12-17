package httpapi

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"slopensearch/internal/apierr"
	"slopensearch/internal/cluster"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/model"
	"slopensearch/internal/settings"
)

func (s *Server) clusterAllocationEnable() string {
	for _, src := range []map[string]any{s.ClusterTransient, s.ClusterPersistent} {
		if v, ok := settings.Find(src, "cluster.routing.allocation.enable"); ok {
			if str, ok := jsonv.ToString(v); ok && str != "" {
				return str
			}
		}
	}
	return "all"
}

func flattenSettingsMap(m map[string]any, prefix string, out map[string]string) {
	for k, v := range m {
		full := k
		if prefix != "" {
			full = prefix + "." + k
		}
		if sub, ok := v.(map[string]any); ok {
			flattenSettingsMap(sub, full, out)
		} else if str, ok := jsonv.ToString(v); ok {
			out[full] = str
		}
	}
}

func (s *Server) clusterAwarenessConfig() (attr string, forced []string, balance bool) {
	rawAttr := s.clusterSettingStr("cluster.routing.allocation.awareness.attributes")
	if rawAttr != "" {
		for _, p := range strings.Split(rawAttr, ",") {
			if p = strings.TrimSpace(p); p != "" {
				attr = p
				break
			}
		}
	}
	if attr != "" {
		rawForced := s.clusterSettingStr("cluster.routing.allocation.awareness.force." + attr + ".values")
		if rawForced != "" {
			for _, p := range strings.Split(rawForced, ",") {
				if p = strings.TrimSpace(p); p != "" {
					forced = append(forced, p)
				}
			}
		}
	}
	balance = strings.EqualFold(strings.TrimSpace(s.clusterSettingStr("cluster.routing.allocation.awareness.balance")), "true")
	return attr, forced, balance
}

func (s *Server) validateAwarenessBalance(r *http.Request, numReplicas int, autoExpand string) *apierr.Error {
	attr, forced, balance := s.clusterAwarenessConfig()
	if !balance || attr == "" || len(forced) == 0 {
		return nil
	}
	ae := strings.TrimSpace(strings.ToLower(autoExpand))
	if ae != "" && ae != "false" {
		return nil
	}
	totalCopies := 1 + numReplicas
	if totalCopies%len(forced) != 0 {
		errType := "validation_exception"
		if r.Header.Get("X-Slop-Forwarded") == "1" {
			errType = "illegal_argument_exception"
		}
		return &apierr.Error{
			Type:   errType,
			Status: 400,
			Reason: fmt.Sprintf("Validation Failed: 1: expected total copies needs to be a multiple of total awareness attributes [%d];", len(forced)),
		}
	}
	return nil
}

func (s *Server) indexAllocationSettings(idx *model.Index) cluster.AllocationSettings {
	flat := map[string]string{}
	flattenSettingsMap(idx.Settings, "", flat)
	cfg := cluster.ParseAllocationFilter(flat, s.clusterAllocationEnable())
	cfg.AwarenessAttr, cfg.ForcedZones, cfg.AwarenessBalance = s.clusterAwarenessConfig()
	if s.allocOverrides != nil {
		if ov := s.allocOverrides[idx.Name]; ov != nil {
			cfg.Overrides = ov
		}
	}
	if s.addedReplicas != nil && s.addedReplicas[idx.Name] {
		cfg.AddedReplica = true
	}
	return cfg
}

func (s *Server) effectiveReplicas(idx *model.Index, snap cluster.Snapshot) int {
	if snap.MultiNode {
		if v, ok := settings.Find(idx.Settings, "index.auto_expand_replicas"); ok {
			if spec, ok := jsonv.ToString(v); ok {
				if eff, ok := cluster.ExpandReplicas(spec, snap.DataNodeCount()); ok {
					return eff
				}
			}
		}
	}
	return idx.NumReplicas()
}

func (s *Server) applyAutoExpandSetting(idx *model.Index) {
	snap := s.clusterSnapshot()
	if !snap.MultiNode {
		return
	}
	if v, ok := settings.Find(idx.Settings, "index.auto_expand_replicas"); ok {
		if spec, ok := jsonv.ToString(v); ok {
			if eff, ok := cluster.ExpandReplicas(spec, snap.DataNodeCount()); ok {
				idx.Settings["index.number_of_replicas"] = strconv.Itoa(eff)
			}
		}
	}
}

func (s *Server) recordAllocLocked(idx *model.Index) {
	if s.lastAlloc == nil {
		s.lastAlloc = map[string]cluster.IndexAllocation{}
	}
	s.lastAlloc[idx.Name] = s.indexAllocation(idx)
}

func (s *Server) onNodeLeft(leftNodeID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.allocOverrides == nil {
		s.allocOverrides = map[string]map[int]*cluster.AllocationOverride{}
	}
	for _, idx := range s.Indices {
		if idx.Closed {
			continue
		}
		prev, ok := s.lastAlloc[idx.Name]
		if !ok {
			continue
		}
		for sh, copies := range prev.Shards {
			leftPrimary := false
			leftReplica := false
			var promotePeer string
			for _, c := range copies {
				if c.State == "STARTED" && c.NodeID == leftNodeID {
					if c.Primary {
						leftPrimary = true
					} else {
						leftReplica = true
					}
				} else if c.State == "STARTED" && !c.Primary && c.NodeID != "" && c.NodeID != leftNodeID && promotePeer == "" {
					promotePeer = c.NodeID
				}
			}
			if !leftPrimary && !leftReplica {
				continue
			}
			if s.allocOverrides[idx.Name] == nil {
				s.allocOverrides[idx.Name] = map[int]*cluster.AllocationOverride{}
			}
			ov := s.allocOverrides[idx.Name][sh]
			if ov == nil {
				ov = &cluster.AllocationOverride{}
				s.allocOverrides[idx.Name][sh] = ov
			}
			ov.LeftNodeID = leftNodeID
			if leftPrimary {
				if promotePeer != "" {
					ov.PrimaryNode = promotePeer
					// Remove promoted node from ReplicaNodes if present.
					var kept []string
					for _, rn := range ov.ReplicaNodes {
						if rn != promotePeer && rn != leftNodeID {
							kept = append(kept, rn)
						}
					}
					ov.ReplicaNodes = kept
					idx.BumpShardPrimaryTerm(sh)
				} else if ov.PrimaryNode == leftNodeID {
					ov.PrimaryNode = ""
				}
			}
		}
		s.applyAutoExpandSetting(idx)
		s.lastAlloc[idx.Name] = s.indexAllocation(idx)
	}
}

func (s *Server) onNodeJoined(joinedNodeID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, idx := range s.Indices {
		if idx.Closed {
			continue
		}
		if s.allocOverrides != nil {
			for _, ov := range s.allocOverrides[idx.Name] {
				if ov.LeftNodeID == joinedNodeID {
					ov.LeftNodeID = ""
				}
			}
		}
		s.applyAutoExpandSetting(idx)
		if s.lastAlloc == nil {
			s.lastAlloc = map[string]cluster.IndexAllocation{}
		}
		s.lastAlloc[idx.Name] = s.indexAllocation(idx)
	}
}

func (s *Server) indexAllocation(idx *model.Index) cluster.IndexAllocation {
	snap := s.clusterSnapshot()
	cfg := s.indexAllocationSettings(idx)
	replicas := s.effectiveReplicas(idx, snap)
	return cluster.AllocateIndex(snap, idx.Name, idx.NumShards(), replicas, cfg)
}

func (s *Server) computeIndexHealthAlloc(idx *model.Index) indexHealth {
	alloc := s.indexAllocation(idx)
	h := indexHealth{NumShards: alloc.NumShards, NumReplicas: alloc.NumReplicas, Status: "green"}
	if idx.Closed {
		return h
	}
	for shIdx, copies := range alloc.Shards {
		_ = shIdx
		sh := shardHealth{Status: "green"}
		for _, c := range copies {
			if c.State == "STARTED" {
				sh.ActiveShards++
				h.Active++
				if c.Primary {
					sh.PrimaryActive = true
					h.ActivePrimary++
				}
			} else {
				sh.Unassigned++
				h.Unassigned++
			}
		}
		if !sh.PrimaryActive {
			sh.Status = "red"
		} else if sh.Unassigned > 0 {
			sh.Status = "yellow"
		}
		h.Status = worstStatus(h.Status, sh.Status)
		h.Shards = append(h.Shards, sh)
	}
	return h
}

func (s *Server) docWriteShardsAlloc(idx *model.Index, shard int) map[string]any {
	snap := s.clusterSnapshot()
	if !snap.MultiNode {
		return map[string]any{"total": idx.NumShards(), "successful": idx.NumShards(), "failed": 0}
	}
	alloc := s.indexAllocation(idx)
	if shard < 0 || shard >= len(alloc.Shards) {
		shard = 0
	}
	total, succ := 0, 0
	for _, c := range alloc.Shards[shard] {
		total++
		if c.State == "STARTED" {
			succ++
		}
	}
	return map[string]any{"total": total, "successful": succ, "failed": 0}
}

func (s *Server) checkWriteWaitForActiveShards(r *http.Request, idx *model.Index, shard int) *apierr.Error {
	snap := s.clusterSnapshot()
	if !snap.MultiNode {
		return waitForActiveShards(r, idx)
	}
	spec := r.URL.Query().Get("wait_for_active_shards")
	if spec == "" {
		if v, ok := settings.Find(idx.Settings, "index.write.wait_for_active_shards"); ok {
			spec, _ = jsonv.ToString(v)
		}
	}
	if spec == "" {
		spec = "1"
	}
	alloc := s.indexAllocation(idx)
	if shard < 0 || shard >= len(alloc.Shards) {
		shard = 0
	}
	totalCopies := len(alloc.Shards[shard])
	activeCopies := 0
	primaryActive := false
	for _, c := range alloc.Shards[shard] {
		if c.State == "STARTED" {
			activeCopies++
			if c.Primary {
				primaryActive = true
			}
		}
	}
	timeout := r.URL.Query().Get("timeout")
	if timeout == "" {
		timeout = "1m"
	}
	if !primaryActive {
		return &apierr.Error{
			Type:   "unavailable_shards_exception",
			Status: 503,
			Reason: fmt.Sprintf("[%s][%d] primary shard is not active Timeout: [%s]", idx.Name, shard, timeout),
		}
	}
	needed := 1
	label := spec
	if strings.EqualFold(spec, "all") {
		needed = totalCopies
		label = "ALL"
	} else if n, err := strconv.Atoi(spec); err == nil && n >= 0 {
		needed = n
	}
	if activeCopies < needed {
		return &apierr.Error{
			Type:   "unavailable_shards_exception",
			Status: 503,
			Reason: fmt.Sprintf("[%s][%d] Not enough active copies to meet shard count of [%s] (have %d, needed %d). Timeout: [%s]",
				idx.Name, shard, label, activeCopies, needed, timeout),
		}
	}
	return nil
}

func (s *Server) createShardsAcknowledged(r *http.Request, idx *model.Index) bool {
	snap := s.clusterSnapshot()
	if !snap.MultiNode {
		return true
	}
	alloc := s.indexAllocation(idx)
	spec := r.URL.Query().Get("wait_for_active_shards")
	if spec == "" {
		if v, ok := settings.Find(idx.Settings, "index.write.wait_for_active_shards"); ok {
			spec, _ = jsonv.ToString(v)
		}
	}
	for _, copies := range alloc.Shards {
		active := 0
		primActive := false
		for _, c := range copies {
			if c.State == "STARTED" {
				active++
				if c.Primary {
					primActive = true
				}
			}
		}
		if !primActive {
			return false
		}
		if strings.EqualFold(spec, "all") && active < len(copies) {
			return false
		}
		if n, err := strconv.Atoi(spec); err == nil && n > active {
			return false
		}
	}
	return true
}

func (s *Server) handleReroute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	body, apiErr := readJSON(r)
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	dryRun := paramBool(r, "dry_run")
	explain := paramBool(r, "explain")
	metric := r.URL.Query().Get("metric")

	s.mu.Lock()
	defer s.mu.Unlock()

	snap := s.clusterSnapshot()
	dataNodes := snap.DataNodes()
	findNode := func(ref string) (cluster.NodeInfo, bool) {
		for _, n := range dataNodes {
			if n.Name == ref || n.ID == ref {
				return n, true
			}
		}
		return cluster.NodeInfo{}, false
	}

	rawCmds, _ := body["commands"].([]any)
	explanations := []any{}
	// Track temporary relocating view for the immediate move response.
	relocating := map[string]map[int][2]string{} // index -> shard -> [fromID, toID]

	for _, rc := range rawCmds {
		cm, ok := rc.(map[string]any)
		if !ok || len(cm) != 1 {
			writeError(w, apierr.Parsing("malformed reroute command"))
			return
		}
		for cmdName, rawParams := range cm {
			params, _ := rawParams.(map[string]any)
			indexName, _ := params["index"].(string)
			shardF, _ := jsonv.ToFloat(params["shard"])
			shardID := int(shardF)
			idx, ok := s.Indices[indexName]
			if !ok {
				writeError(w, apierr.IndexNotFound(indexName))
				return
			}
			if shardID < 0 || shardID >= idx.NumShards() {
				writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: fmt.Sprintf("invalid shard [%d] for index [%s]", shardID, indexName)})
				return
			}
			alloc := s.indexAllocation(idx)
			cfg := s.indexAllocationSettings(idx)

			switch cmdName {
			case "move":
				fromRef, _ := params["from_node"].(string)
				toRef, _ := params["to_node"].(string)
				fromNode, ok := findNode(fromRef)
				if !ok {
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: fmt.Sprintf("failed to resolve [%s], no matching nodes", fromRef)})
					return
				}
				toNode, ok := findNode(toRef)
				if !ok {
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: fmt.Sprintf("failed to resolve [%s], no matching nodes", toRef)})
					return
				}
				var foundCopy *cluster.ShardCopy
				sameShard := false
				for i := range alloc.Shards[shardID] {
					c := &alloc.Shards[shardID][i]
					if c.State == "STARTED" && c.NodeID == fromNode.ID {
						foundCopy = c
					}
					if c.State == "STARTED" && c.NodeID == toNode.ID {
						sameShard = true
					}
				}
				if foundCopy == nil {
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: fmt.Sprintf("[move_allocation] can't move %d, failed to find it on node {%s}", shardID, fromNode.Name)})
					return
				}
				if sameShard {
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: fmt.Sprintf("[move_allocation] can't move [%s][%d], from {%s}, to {%s}, allocation is not allowed", indexName, shardID, fromNode.Name, toNode.Name)})
					return
				}
				if explain {
					explanations = append(explanations, map[string]any{
						"command": "move",
						"parameters": map[string]any{
							"index": indexName, "shard": shardID, "from_node": fromRef, "to_node": toRef,
						},
						"decisions": []any{
							map[string]any{"decider": "same_shard", "decision": "YES", "explanation": "the shard does not exist on the same node"},
							map[string]any{"decider": "enable", "decision": "YES", "explanation": "all allocations are allowed"},
						},
					})
				}
				if !dryRun {
					if s.allocOverrides == nil {
						s.allocOverrides = map[string]map[int]*cluster.AllocationOverride{}
					}
					if s.allocOverrides[indexName] == nil {
						s.allocOverrides[indexName] = map[int]*cluster.AllocationOverride{}
					}
					ov := s.allocOverrides[indexName][shardID]
					if ov == nil {
						ov = &cluster.AllocationOverride{}
						s.allocOverrides[indexName][shardID] = ov
					}
					if foundCopy.Primary {
						ov.PrimaryNode = toNode.ID
					} else {
						ov.ReplicaNodes = []string{toNode.ID}
					}
					if relocating[indexName] == nil {
						relocating[indexName] = map[int][2]string{}
					}
					relocating[indexName][shardID] = [2]string{fromNode.ID, toNode.ID}
				}

			case "cancel":
				nodeRef, _ := params["node"].(string)
				allowPrimary, _ := params["allow_primary"].(bool)
				node, ok := findNode(nodeRef)
				if !ok {
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: fmt.Sprintf("failed to resolve [%s], no matching nodes", nodeRef)})
					return
				}
				var foundCopy *cluster.ShardCopy
				for i := range alloc.Shards[shardID] {
					c := &alloc.Shards[shardID][i]
					if c.State == "STARTED" && c.NodeID == node.ID {
						foundCopy = c
						break
					}
				}
				if foundCopy == nil {
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: fmt.Sprintf("[cancel_allocation] can't cancel %d on node {%s}, shard not found", shardID, node.Name)})
					return
				}
				if foundCopy.Primary && !allowPrimary {
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: fmt.Sprintf("[cancel_allocation] can't cancel %d on node {%s}, shard is primary and started", shardID, node.Name)})
					return
				}
				if !dryRun && !foundCopy.Primary {
					if s.allocOverrides == nil {
						s.allocOverrides = map[string]map[int]*cluster.AllocationOverride{}
					}
					if s.allocOverrides[indexName] == nil {
						s.allocOverrides[indexName] = map[int]*cluster.AllocationOverride{}
					}
					ov := s.allocOverrides[indexName][shardID]
					if ov == nil {
						ov = &cluster.AllocationOverride{}
						s.allocOverrides[indexName][shardID] = ov
					}
					ov.CancelledReplicas++
					ov.CancelReason = "REROUTE_CANCELLED"
					ov.ReplicaNodes = nil
				}

			case "allocate_replica":
				nodeRef, _ := params["node"].(string)
				node, ok := findNode(nodeRef)
				if !ok {
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: fmt.Sprintf("failed to resolve [%s], no matching nodes", nodeRef)})
					return
				}
				alreadyOnNode := false
				hasUnassignedReplica := false
				for _, c := range alloc.Shards[shardID] {
					if c.State == "STARTED" && c.NodeID == node.ID {
						alreadyOnNode = true
					}
					if !c.Primary && c.State == "UNASSIGNED" {
						hasUnassignedReplica = true
					}
				}
				if alreadyOnNode || !hasUnassignedReplica {
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: fmt.Sprintf("[allocate_replica] allocation of [%s][%d] on node {%s} is not allowed", indexName, shardID, node.Name)})
					return
				}
				if ok, _ := cluster.NodePassesFilters(node, cfg); !ok {
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: fmt.Sprintf("[allocate_replica] allocation of [%s][%d] on node {%s} is not allowed", indexName, shardID, node.Name)})
					return
				}
				if !dryRun {
					if s.allocOverrides == nil {
						s.allocOverrides = map[string]map[int]*cluster.AllocationOverride{}
					}
					if s.allocOverrides[indexName] == nil {
						s.allocOverrides[indexName] = map[int]*cluster.AllocationOverride{}
					}
					ov := s.allocOverrides[indexName][shardID]
					if ov == nil {
						ov = &cluster.AllocationOverride{}
						s.allocOverrides[indexName][shardID] = ov
					}
					ov.ReplicaNodes = append(ov.ReplicaNodes, node.ID)
					if ov.CancelledReplicas > 0 {
						ov.CancelledReplicas--
					}
				}
			default:
				writeError(w, apierr.Parsing("unknown reroute command ["+cmdName+"]"))
				return
			}
		}
	}

	var stateOut map[string]any
	if metric == "none" || metric == "_none" {
		stateOut = map[string]any{"cluster_uuid": snap.ClusterUUID}
	} else {
		indices, _ := s.resolveIndices("*", resolveOpts{wildcardClosed: true})
		rt := s.buildRoutingTable(indices)
		// Apply immediate RELOCATING snapshot for move commands so the caller sees RELOCATING.
		if len(relocating) > 0 {
			if rtIndices, ok := rt["indices"].(map[string]any); ok {
				for idxName, shMap := range relocating {
					if idxEntry, ok := rtIndices[idxName].(map[string]any); ok {
						if shTable, ok := idxEntry["shards"].(map[string]any); ok {
							for shID, pair := range shMap {
								if copies, ok := shTable[strconv.Itoa(shID)].([]any); ok {
									for _, cp := range copies {
										if cm, ok := cp.(map[string]any); ok && cm["node"] == pair[1] {
											cm["state"] = "RELOCATING"
											cm["node"] = pair[0]
											cm["relocating_node"] = pair[1]
										}
									}
								}
							}
						}
					}
				}
			}
		}
		stateOut = map[string]any{
			"cluster_uuid":         snap.ClusterUUID,
			"version":              s.StateVersion,
			"master_node":          snap.ManagerID,
			"cluster_manager_node": snap.ManagerID,
			"routing_table":        rt,
		}
	}
	resp := map[string]any{"acknowledged": true, "state": stateOut}
	if explain {
		resp["explanations"] = explanations
	}
	writeJSON(w, 200, resp)
}
