package httpapi

import (
	"net/http"

	"slopensearch/internal/apierr"
	"slopensearch/internal/cluster"
)

func (s *Server) handleSearchShards(w http.ResponseWriter, r *http.Request, indexSpec string) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w, r, "GET", "POST")
		return
	}
	defer s.lockAllIndicesRead()()
	indices, apiErr := s.resolveIndices(indexSpec, resolveOpts{missing404: true, wildcardClosed: true})
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	snap := s.clusterSnapshot()
	pref := r.URL.Query().Get("preference")
	sf := newShardFilter(r, indices)
	indicesOut := map[string]any{}
	shardsOut := []any{}
	nodesOut := map[string]any{}
	for _, n := range snap.Nodes {
		taddr := n.TransportAddr
		if taddr == "" {
			taddr = nodeTransport
		}
		attrs := nodeAttributes()
		for k, v := range n.Attrs {
			attrs[k] = v
		}
		nodesOut[n.ID] = map[string]any{
			"name":              n.Name,
			"ephemeral_id":      nodeEphemeral,
			"transport_address": taddr,
			"attributes":        attrs,
			"roles":             n.Roles,
		}
	}
	for _, idx := range indices {
		indicesOut[idx.Name] = map[string]any{}
		alloc := s.indexAllocation(idx)
		for shard := 0; shard < idx.NumShards(); shard++ {
			if !sf.allowsShard(idx, shard) {
				continue
			}
			chosen, selErr := cluster.SelectShardCopies(snap, alloc.Shards[shard], pref)
			if selErr != nil {
				writeError(w, &apierr.Error{Type: "illegal_argument_exception", Reason: selErr.Error(), Status: 400})
				return
			}
			group := make([]any, 0, len(chosen))
			for _, c := range chosen {
				group = append(group, map[string]any{
					"index":   idx.Name,
					"shard":   shard,
					"primary": c.Primary,
					"state":   c.State,
					"node":    c.NodeID,
				})
			}
			shardsOut = append(shardsOut, group)
		}
	}
	writeJSON(w, 200, map[string]any{
		"nodes":   nodesOut,
		"indices": indicesOut,
		"shards":  shardsOut,
	})
}
