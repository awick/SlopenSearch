package cluster

import (
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ShardCopy describes one allocated or unassigned primary/replica copy of a shard.
type ShardCopy struct {
	Index             string
	Shard             int
	Primary           bool
	State             string // "STARTED", "UNASSIGNED", "RELOCATING"
	NodeID            string
	NodeName          string
	RelocatingNodeID  string
	UnassignedReason  string
	UnassignedDetails string
}

// AllocationOverride records explicit per-shard overrides from /_cluster/reroute.
type AllocationOverride struct {
	// PrimaryNode forces primary placement on this node ID (if live & allowed).
	PrimaryNode string
	// ReplicaNodes forces replica placement on these node IDs.
	ReplicaNodes []string
	// CancelledReplicas counts replicas explicitly cancelled via reroute.
	CancelledReplicas int
	// CancelReason records the unassigned reason ("REROUTE_CANCELLED", "REPLICA_ADDED").
	CancelReason string
	// LeftNodeID records the node ID that left while holding a copy of this shard.
	LeftNodeID string
}

// IndexAllocation holds all shard copies of one index.
type IndexAllocation struct {
	Index       string
	NumShards   int
	NumReplicas int
	Shards      [][]ShardCopy // Shards[shardID] = copies (primary first, then replicas)
}

// ExpandReplicas computes the effective replica count from an
// index.auto_expand_replicas spec like "0-all", "0-1", "1-2", "0-5".
func ExpandReplicas(spec string, dataNodeCount int) (int, bool) {
	spec = strings.TrimSpace(strings.ToLower(spec))
	if spec == "" || spec == "false" {
		return 0, false
	}
	loStr, hiStr, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, false
	}
	lo, err := strconv.Atoi(strings.TrimSpace(loStr))
	if err != nil || lo < 0 {
		return 0, false
	}
	maxCap := dataNodeCount - 1
	if maxCap < 0 {
		maxCap = 0
	}
	var hi int
	hiStr = strings.TrimSpace(hiStr)
	if hiStr == "all" {
		hi = maxCap
	} else {
		hi, err = strconv.Atoi(hiStr)
		if err != nil || hi < lo {
			return 0, false
		}
	}
	eff := maxCap
	if eff < lo {
		eff = lo
	}
	if eff > hi {
		eff = hi
	}
	return eff, true
}

// AllocationSettings captures index- and cluster-level allocation constraints.
type AllocationSettings struct {
	ClusterEnable    string                      // "", "all", "primaries", "new_primaries", "none"
	Require          map[string][]string         // attr -> allowed values (OR within attr, AND across attrs)
	Include          map[string][]string         // attr -> allowed values (OR across all attrs)
	Exclude          map[string][]string         // attr -> excluded values (NOR across all attrs)
	TotalShardsLimit int                         // <= 0 means unlimited
	Overrides        map[int]*AllocationOverride // per-shard reroute overrides
	AddedReplica     bool                        // true if replicas were dynamically increased
	AwarenessAttr    string                      // e.g. "zone"
	ForcedZones      []string                    // e.g. ["dc1", "dc2", "dc3"]
	AwarenessBalance bool                        // cluster.routing.allocation.awareness.balance
}

func nodeMatchesAttrValue(n NodeInfo, attr, want string) bool {
	switch attr {
	case "_name":
		return n.Name == want
	case "_id":
		return n.ID == want
	case "_ip", "_host":
		return want == "127.0.0.1" || want == "localhost"
	default:
		return n.Attrs[attr] == want
	}
}

// NodePassesFilters checks require/include/exclude filters for one node and
// returns (ok, explanation).
func NodePassesFilters(n NodeInfo, cfg AllocationSettings) (bool, string) {
	if len(cfg.Require) > 0 {
		keys := make([]string, 0, len(cfg.Require))
		for k := range cfg.Require {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var filterParts []string
		failed := false
		for _, k := range keys {
			vals := cfg.Require[k]
			matched := false
			for _, v := range vals {
				filterParts = append(filterParts, fmt.Sprintf(`%s:%q`, k, v))
				if nodeMatchesAttrValue(n, k, v) {
					matched = true
				}
			}
			if !matched {
				failed = true
			}
		}
		if failed {
			return false, fmt.Sprintf("node does not match index setting [index.routing.allocation.require] filters [%s]", strings.Join(filterParts, ","))
		}
	}
	if len(cfg.Include) > 0 {
		matchedAny := false
		var filterParts []string
		keys := make([]string, 0, len(cfg.Include))
		for k := range cfg.Include {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			for _, v := range cfg.Include[k] {
				filterParts = append(filterParts, fmt.Sprintf(`%s:%q`, k, v))
				if nodeMatchesAttrValue(n, k, v) {
					matchedAny = true
				}
			}
		}
		if !matchedAny {
			return false, fmt.Sprintf("node does not match index setting [index.routing.allocation.include] filters [%s]", strings.Join(filterParts, ","))
		}
	}
	if len(cfg.Exclude) > 0 {
		keys := make([]string, 0, len(cfg.Exclude))
		for k := range cfg.Exclude {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			for _, v := range cfg.Exclude[k] {
				if nodeMatchesAttrValue(n, k, v) {
					return false, fmt.Sprintf(`node matches index setting [index.routing.allocation.exclude] filters [%s:%q]`, k, v)
				}
			}
		}
	}
	return true, ""
}

// AllocateIndex deterministically allocates primary and replica shards across
// the live data nodes in snap, honoring allocation settings and reroute overrides.
func AllocateIndex(snap Snapshot, indexName string, numShards, numReplicas int, cfg AllocationSettings) IndexAllocation {
	dataNodes := snap.DataNodes()
	alloc := IndexAllocation{
		Index:       indexName,
		NumShards:   numShards,
		NumReplicas: numReplicas,
		Shards:      make([][]ShardCopy, numShards),
	}
	if !snap.MultiNode {
		// Single-node mode preserves legacy behavior.
		for s := 0; s < numShards; s++ {
			copies := make([]ShardCopy, 0, 1+numReplicas)
			copies = append(copies, ShardCopy{
				Index: indexName, Shard: s, Primary: true, State: "STARTED",
				NodeID: snap.Local.ID, NodeName: snap.Local.Name,
			})
			for r := 0; r < numReplicas; r++ {
				copies = append(copies, ShardCopy{
					Index: indexName, Shard: s, Primary: false, State: "UNASSIGNED",
					UnassignedReason: "INDEX_CREATED",
				})
			}
			alloc.Shards[s] = copies
		}
		return alloc
	}

	enable := strings.ToLower(strings.TrimSpace(cfg.ClusterEnable))
	if enable == "" {
		enable = "all"
	}
	allowPrimaries := enable != "none"
	allowReplicas := enable == "all"

	eligible := make([]NodeInfo, 0, len(dataNodes))
	eligibleByID := map[string]NodeInfo{}
	for _, n := range dataNodes {
		if ok, _ := NodePassesFilters(n, cfg); ok {
			eligible = append(eligible, n)
			eligibleByID[n.ID] = n
		}
	}

	perNodeCount := map[string]int{}
	canTake := func(nodeID string, used map[string]bool) bool {
		if used[nodeID] {
			return false
		}
		if cfg.TotalShardsLimit > 0 && perNodeCount[nodeID] >= cfg.TotalShardsLimit {
			return false
		}
		return true
	}

	// Zone awareness setup.
	awAttr := strings.TrimSpace(cfg.AwarenessAttr)
	totalZones := 0
	maxPerZone := 0
	if awAttr != "" {
		zoneSet := map[string]bool{}
		for _, n := range dataNodes {
			if z := n.Attrs[awAttr]; z != "" {
				zoneSet[z] = true
			}
		}
		for _, z := range cfg.ForcedZones {
			if z != "" {
				zoneSet[z] = true
			}
		}
		totalZones = len(zoneSet)
		if totalZones > 0 {
			totalCopies := 1 + numReplicas
			maxPerZone = (totalCopies + totalZones - 1) / totalZones
		}
	}
	zoneCountsPerShard := make([]map[string]int, numShards)
	for s := 0; s < numShards; s++ {
		zoneCountsPerShard[s] = map[string]int{}
	}

	// Pass 1: allocate all primaries first so primaries win total_shards_per_node.
	primaries := make([]ShardCopy, numShards)
	usedPerShard := make([]map[string]bool, numShards)
	for s := 0; s < numShards; s++ {
		usedPerShard[s] = map[string]bool{}
		var ov *AllocationOverride
		if cfg.Overrides != nil {
			ov = cfg.Overrides[s]
		}
		if !allowPrimaries || len(eligible) == 0 {
			reason := "INDEX_CREATED"
			details := ""
			if ov != nil && ov.LeftNodeID != "" {
				reason = "NODE_LEFT"
				details = fmt.Sprintf("node_left [%s]", ov.LeftNodeID)
			}
			primaries[s] = ShardCopy{
				Index: indexName, Shard: s, Primary: true, State: "UNASSIGNED",
				UnassignedReason: reason, UnassignedDetails: details,
			}
			continue
		}
		var chosen *NodeInfo
		if ov != nil && ov.PrimaryNode != "" {
			if n, ok := eligibleByID[ov.PrimaryNode]; ok && canTake(n.ID, usedPerShard[s]) {
				chosen = &n
			}
		}
		if chosen == nil {
			for k := 0; k < len(eligible); k++ {
				cand := eligible[(s+k)%len(eligible)]
				if canTake(cand.ID, usedPerShard[s]) {
					chosen = &cand
					break
				}
			}
		}
		if chosen != nil {
			perNodeCount[chosen.ID]++
			usedPerShard[s][chosen.ID] = true
			if awAttr != "" {
				if z := chosen.Attrs[awAttr]; z != "" {
					zoneCountsPerShard[s][z]++
				}
			}
			primaries[s] = ShardCopy{
				Index: indexName, Shard: s, Primary: true, State: "STARTED",
				NodeID: chosen.ID, NodeName: chosen.Name,
			}
		} else {
			reason := "INDEX_CREATED"
			details := ""
			if ov := cfg.Overrides[s]; ov != nil && ov.LeftNodeID != "" {
				reason = "NODE_LEFT"
				details = fmt.Sprintf("node_left [%s]", ov.LeftNodeID)
			}
			primaries[s] = ShardCopy{
				Index: indexName, Shard: s, Primary: true, State: "UNASSIGNED",
				UnassignedReason: reason, UnassignedDetails: details,
			}
		}
	}

	// Pass 2: allocate replicas.
	for s := 0; s < numShards; s++ {
		copies := make([]ShardCopy, 0, 1+numReplicas)
		copies = append(copies, primaries[s])
		var ov *AllocationOverride
		if cfg.Overrides != nil {
			ov = cfg.Overrides[s]
		}
		forcedReplicas := []string(nil)
		cancelled := 0
		cancelReason := "INDEX_CREATED"
		if cfg.AddedReplica {
			cancelReason = "REPLICA_ADDED"
		}
		if ov != nil {
			forcedReplicas = ov.ReplicaNodes
			cancelled = ov.CancelledReplicas
			if ov.CancelReason != "" {
				cancelReason = ov.CancelReason
			}
		}
		for r := 0; r < numReplicas; r++ {
			if primaries[s].State != "STARTED" {
				copies = append(copies, ShardCopy{
					Index: indexName, Shard: s, Primary: false, State: "UNASSIGNED",
					UnassignedReason: cancelReason,
				})
				continue
			}
			// Explicit allocate_replica override takes precedence even when enable=primaries.
			if r < len(forcedReplicas) && forcedReplicas[r] != "" {
				if n, ok := eligibleByID[forcedReplicas[r]]; ok && canTake(n.ID, usedPerShard[s]) {
					perNodeCount[n.ID]++
					usedPerShard[s][n.ID] = true
					if awAttr != "" {
						if z := n.Attrs[awAttr]; z != "" {
							zoneCountsPerShard[s][z]++
						}
					}
					copies = append(copies, ShardCopy{
						Index: indexName, Shard: s, Primary: false, State: "STARTED",
						NodeID: n.ID, NodeName: n.Name,
					})
					continue
				}
			}
			if !allowReplicas || r >= numReplicas-cancelled {
				reason := cancelReason
				if r >= numReplicas-cancelled && ov != nil && ov.CancelReason != "" {
					reason = ov.CancelReason
				}
				copies = append(copies, ShardCopy{
					Index: indexName, Shard: s, Primary: false, State: "UNASSIGNED",
					UnassignedReason: reason,
				})
				continue
			}
			var chosen *NodeInfo
			if awAttr != "" && maxPerZone > 0 {
				bestZoneCnt := maxPerZone
				for k := 0; k < len(eligible); k++ {
					cand := eligible[(s+r+1+k)%len(eligible)]
					if !canTake(cand.ID, usedPerShard[s]) {
						continue
					}
					z := cand.Attrs[awAttr]
					zc := zoneCountsPerShard[s][z]
					if len(cfg.ForcedZones) > 0 && zc >= maxPerZone {
						continue
					}
					if zc < bestZoneCnt || (chosen == nil && len(cfg.ForcedZones) == 0) {
						cp := cand
						chosen = &cp
						bestZoneCnt = zc
						if zc == 0 {
							break
						}
					}
				}
			} else {
				for k := 0; k < len(eligible); k++ {
					cand := eligible[(s+r+1+k)%len(eligible)]
					if canTake(cand.ID, usedPerShard[s]) {
						chosen = &cand
						break
					}
				}
			}
			if chosen != nil {
				perNodeCount[chosen.ID]++
				usedPerShard[s][chosen.ID] = true
				if awAttr != "" {
					if z := chosen.Attrs[awAttr]; z != "" {
						zoneCountsPerShard[s][z]++
					}
				}
				copies = append(copies, ShardCopy{
					Index: indexName, Shard: s, Primary: false, State: "STARTED",
					NodeID: chosen.ID, NodeName: chosen.Name,
				})
			} else {
				reason := cancelReason
				details := ""
				if ov != nil && ov.LeftNodeID != "" {
					reason = "NODE_LEFT"
					details = fmt.Sprintf("node_left [%s]", ov.LeftNodeID)
				}
				copies = append(copies, ShardCopy{
					Index: indexName, Shard: s, Primary: false, State: "UNASSIGNED",
					UnassignedReason: reason, UnassignedDetails: details,
				})
			}
		}
		alloc.Shards[s] = copies
	}
	return alloc
}

// ExplainUnassigned builds an OpenSearch-compatible /_cluster/allocation/explain
// payload for a shard of alloc.
func ExplainUnassigned(snap Snapshot, alloc IndexAllocation, shard int, primary bool, cfg AllocationSettings) map[string]any {
	dataNodes := snap.DataNodes()
	copies := alloc.Shards[shard]
	var target *ShardCopy
	for i := range copies {
		if copies[i].Primary == primary && copies[i].State == "UNASSIGNED" {
			target = &copies[i]
			break
		}
	}
	if target == nil {
		for i := range copies {
			if copies[i].Primary == primary {
				target = &copies[i]
				break
			}
		}
	}
	if target == nil || target.State == "STARTED" {
		nodeName, nodeID := "", ""
		if target != nil {
			nodeName, nodeID = target.NodeName, target.NodeID
		}
		return map[string]any{
			"index":         alloc.Index,
			"shard":         shard,
			"primary":       primary,
			"current_state": "started",
			"current_node":  map[string]any{"id": nodeID, "name": nodeName},
			"can_remain_on_current_node": "yes",
		}
	}

	enable := strings.ToLower(strings.TrimSpace(cfg.ClusterEnable))
	if enable == "" {
		enable = "all"
	}
	// Count shards of this index currently on each node and per awareness zone.
	perNode := map[string]int{}
	hasThisShard := map[string]bool{}
	zoneCounts := map[string]int{}
	awAttr := strings.TrimSpace(cfg.AwarenessAttr)
	totalZones := 0
	maxPerZone := 0
	totalCopies := 1 + alloc.NumReplicas
	if awAttr != "" {
		zset := map[string]bool{}
		for _, dn := range dataNodes {
			if z := dn.Attrs[awAttr]; z != "" {
				zset[z] = true
			}
		}
		for _, z := range cfg.ForcedZones {
			if z != "" {
				zset[z] = true
			}
		}
		totalZones = len(zset)
		if totalZones > 0 {
			maxPerZone = (totalCopies + totalZones - 1) / totalZones
		}
	}
	nodeByID := map[string]NodeInfo{}
	for _, dn := range dataNodes {
		nodeByID[dn.ID] = dn
	}
	for sIdx, sh := range alloc.Shards {
		for _, c := range sh {
			if c.State == "STARTED" && c.NodeID != "" {
				perNode[c.NodeID]++
				if sIdx == shard {
					hasThisShard[c.NodeID] = true
					if awAttr != "" {
						if z := nodeByID[c.NodeID].Attrs[awAttr]; z != "" {
							zoneCounts[z]++
						}
					}
				}
			}
		}
	}

	decisions := make([]any, 0, len(dataNodes))
	canAllocateAny := false
	for _, n := range dataNodes {
		decs := []any{}
		no := false
		if enable == "none" || (!primary && enable != "all") {
			no = true
			decs = append(decs, map[string]any{
				"decider":     "enable",
				"decision":    "NO",
				"explanation": fmt.Sprintf("no allocations are allowed due to cluster setting [cluster.routing.allocation.enable=%s]", enable),
			})
		} else {
			if ok, reason := NodePassesFilters(n, cfg); !ok {
				no = true
				decs = append(decs, map[string]any{
					"decider":     "filter",
					"decision":    "NO",
					"explanation": reason,
				})
			}
			if hasThisShard[n.ID] {
				no = true
				decs = append(decs, map[string]any{
					"decider":     "same_shard",
					"decision":    "NO",
					"explanation": fmt.Sprintf("a copy of this shard is already allocated to this node [[%s][%d]]", alloc.Index, shard),
				})
			}
			if cfg.TotalShardsLimit > 0 && perNode[n.ID] >= cfg.TotalShardsLimit {
				no = true
				decs = append(decs, map[string]any{
					"decider":     "shards_limit",
					"decision":    "NO",
					"explanation": fmt.Sprintf("too many shards [%d] allocated to this node for index [%s], index setting [index.routing.allocation.total_shards_per_node=%d]", perNode[n.ID], alloc.Index, cfg.TotalShardsLimit),
				})
			}
			if awAttr != "" && len(cfg.ForcedZones) > 0 && maxPerZone > 0 {
				nz := n.Attrs[awAttr]
				if nz != "" && zoneCounts[nz] >= maxPerZone {
					no = true
					decs = append(decs, map[string]any{
						"decider":  "awareness",
						"decision": "NO",
						"explanation": fmt.Sprintf(
							"there are too many copies of the shard allocated to nodes with attribute [%s], there are [%d] total configured shard copies for this shard id and [%d] total attribute values, matched set of [%d] already allocated copies for attribute value [%s]",
							awAttr, totalCopies, totalZones, zoneCounts[nz], nz,
						),
					})
				}
			}
		}
		decisionStr := "yes"
		if no {
			decisionStr = "no"
		} else {
			canAllocateAny = true
		}
		decisions = append(decisions, map[string]any{
			"node_id":           n.ID,
			"node_name":         n.Name,
			"transport_address": n.TransportAddr,
			"node_attributes":   n.Attrs,
			"node_decision":     decisionStr,
			"deciders":          decs,
		})
	}
	canAlloc := "no"
	expl := "cannot allocate because allocation is not permitted to any of the nodes"
	if canAllocateAny {
		canAlloc = "yes"
		expl = "can allocate the shard"
	}
	reason := target.UnassignedReason
	if reason == "" {
		reason = "INDEX_CREATED"
	}
	unassignedInfo := map[string]any{
		"reason":                 reason,
		"last_allocation_status": "no_attempt",
	}
	if target.UnassignedDetails != "" {
		unassignedInfo["details"] = target.UnassignedDetails
	}
	return map[string]any{
		"index":                     alloc.Index,
		"shard":                     shard,
		"primary":                   primary,
		"current_state":             "unassigned",
		"unassigned_info":           unassignedInfo,
		"can_allocate":              canAlloc,
		"allocate_explanation":      expl,
		"node_allocation_decisions": decisions,
	}
}

// SelectShardCopies filters and orders the STARTED copies of one shard according
// to OpenSearch's preference parameter. For _only_nodes with no matching copy it
// returns a non-nil error matching OpenSearch's illegal_argument_exception reason.
func SelectShardCopies(snap Snapshot, copies []ShardCopy, preference string) ([]ShardCopy, error) {
	started := make([]ShardCopy, 0, len(copies))
	for _, c := range copies {
		if c.State == "STARTED" {
			started = append(started, c)
		}
	}
	// Strip leading _shards:...|<pref> prefix if present.
	pref := strings.TrimSpace(preference)
	if strings.HasPrefix(pref, "_shards:") {
		if _, rest, ok := strings.Cut(pref, "|"); ok {
			pref = strings.TrimSpace(rest)
		} else {
			pref = ""
		}
	}
	if pref == "" {
		return started, nil
	}
	byID := make(map[string]NodeInfo, len(snap.Nodes))
	for _, n := range snap.Nodes {
		byID[n.ID] = n
	}
	switch {
	case pref == "_primary" || pref == "_primary_first":
		prim := make([]ShardCopy, 0, 1)
		rest := make([]ShardCopy, 0, len(started))
		for _, c := range started {
			if c.Primary {
				prim = append(prim, c)
			} else {
				rest = append(rest, c)
			}
		}
		if pref == "_primary" {
			return prim, nil
		}
		return append(prim, rest...), nil

	case pref == "_replica" || pref == "_replica_first":
		reps := make([]ShardCopy, 0, len(started))
		prim := make([]ShardCopy, 0, 1)
		for _, c := range started {
			if !c.Primary {
				reps = append(reps, c)
			} else {
				prim = append(prim, c)
			}
		}
		if pref == "_replica" {
			return reps, nil
		}
		return append(reps, prim...), nil

	case pref == "_only_local":
		out := make([]ShardCopy, 0, 1)
		for _, c := range started {
			if c.NodeID == snap.Local.ID {
				out = append(out, c)
			}
		}
		return out, nil

	case pref == "_local":
		local := make([]ShardCopy, 0, 1)
		other := make([]ShardCopy, 0, len(started))
		for _, c := range started {
			if c.NodeID == snap.Local.ID {
				local = append(local, c)
			} else {
				other = append(other, c)
			}
		}
		return append(local, other...), nil

	case strings.HasPrefix(pref, "_only_nodes:"):
		spec := strings.TrimPrefix(pref, "_only_nodes:")
		matchedNodes := SelectNodes(snap.Nodes, snap.Local.ID, snap.ManagerID, spec)
		allowed := make(map[string]bool, len(matchedNodes))
		for _, n := range matchedNodes {
			allowed[n.ID] = true
		}
		out := make([]ShardCopy, 0, len(started))
		for _, c := range started {
			if allowed[c.NodeID] {
				out = append(out, c)
			}
		}
		if len(out) == 0 && len(copies) > 0 {
			return nil, fmt.Errorf("no data nodes with criteria [%s] found for shard: [%s][%d]", spec, copies[0].Index, copies[0].Shard)
		}
		return out, nil

	case strings.HasPrefix(pref, "_prefer_nodes:"):
		ids := strings.Split(strings.TrimPrefix(pref, "_prefer_nodes:"), ",")
		prefSet := make(map[string]bool, len(ids))
		for _, id := range ids {
			prefSet[strings.TrimSpace(id)] = true
		}
		preferred := make([]ShardCopy, 0, len(started))
		other := make([]ShardCopy, 0, len(started))
		for _, c := range started {
			if prefSet[c.NodeID] {
				preferred = append(preferred, c)
			} else {
				other = append(other, c)
			}
		}
		return append(preferred, other...), nil

	default:
		// Custom preference string: deterministically pick a copy order across all coordinators.
		if len(started) <= 1 {
			return started, nil
		}
		sorted := append([]ShardCopy{}, started...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].NodeID < sorted[j].NodeID })
		h := fnv.New64a()
		_, _ = h.Write([]byte(pref))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(sorted[0].Index))
		_, _ = h.Write([]byte(strconv.Itoa(sorted[0].Shard)))
		offset := int(h.Sum64() % uint64(len(sorted)))
		out := make([]ShardCopy, 0, len(sorted))
		for i := 0; i < len(sorted); i++ {
			out = append(out, sorted[(offset+i)%len(sorted)])
		}
		_ = byID
		return out, nil
	}
}

// ParseAllocationFilter extracts index.routing.allocation.{require,include,exclude}.*
// and total_shards_per_node from a flattened index settings map.
func ParseAllocationFilter(flatSettings map[string]string, clusterEnable string) AllocationSettings {
	cfg := AllocationSettings{
		ClusterEnable: clusterEnable,
		Require:       map[string][]string{},
		Include:       map[string][]string{},
		Exclude:       map[string][]string{},
	}
	for k, v := range flatSettings {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		switch {
		case strings.HasPrefix(k, "index.routing.allocation.require."):
			attr := strings.TrimPrefix(k, "index.routing.allocation.require.")
			cfg.Require[attr] = splitCSV(v)
		case strings.HasPrefix(k, "index.routing.allocation.include."):
			attr := strings.TrimPrefix(k, "index.routing.allocation.include.")
			cfg.Include[attr] = splitCSV(v)
		case strings.HasPrefix(k, "index.routing.allocation.exclude."):
			attr := strings.TrimPrefix(k, "index.routing.allocation.exclude.")
			cfg.Exclude[attr] = splitCSV(v)
		case k == "index.routing.allocation.total_shards_per_node":
			if n, err := strconv.Atoi(v); err == nil {
				cfg.TotalShardsLimit = n
			}
		}
	}
	return cfg
}

func splitCSV(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}
