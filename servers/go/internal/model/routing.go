package model

import (
	"math/bits"
	"sync"

	"slopensearch/internal/murmur3"
	"slopensearch/internal/settings"
)

// Shard routing as OpenSearch's OperationRouting computes it: Murmur3 of the
// routing value (the _id without one), plus the partition offset of the _id
// on a partitioned index, floorMod the number of routing shards, divided by
// the routing factor. Shards are not stored: they follow from the _id and
// the stored routing value.

// RoutingNumShards is index.number_of_routing_shards, by default the largest
// number_of_shards * 2^x <= 1024 (at least one split).
func (idx *Index) RoutingNumShards() int {
	return idx.routingNumShards(idx.NumShards())
}

func (idx *Index) routingNumShards(n int) int {
	if v, ok := settings.Int(idx.Settings, "number_of_routing_shards"); ok && v >= n && v > 0 {
		return v
	}
	return DefaultRoutingNumShards(n)
}

// DefaultRoutingNumShards is MetadataCreateIndexService.calculateNumRoutingShards.
func DefaultRoutingNumShards(numShards int) int {
	if numShards < 1 {
		return 1
	}
	log2NumShards := 32 - bits.LeadingZeros32(uint32(numShards-1))
	splits := max(10-log2NumShards, 1)
	return numShards << splits
}

// RoutingPartitionSize is index.routing_partition_size (1: not partitioned).
func (idx *Index) RoutingPartitionSize() int {
	if v, ok := settings.Int(idx.Settings, "routing_partition_size"); ok && v > 1 {
		return v
	}
	return 1
}

func floorMod(a, n int64) int64 {
	return ((a % n) + n) % n
}

type shardRouting struct{ shards, routingShards, partitionSize int }

func (idx *Index) shardRouting() shardRouting {
	n := idx.NumShards()
	if n <= 1 {
		return shardRouting{n, n, 1}
	}
	return shardRouting{n, idx.routingNumShards(n), idx.RoutingPartitionSize()}
}

// shardForRouting is calculateScaledShardId.
func (r shardRouting) shardForRouting(routing string, partitionOffset int) int {
	if r.shards <= 1 {
		return 0
	}
	factor := r.routingShards / r.shards
	h := int64(murmur3.HashRouting(routing)) + int64(partitionOffset)
	// Java adds in int arithmetic
	h = int64(int32(h))
	return int(floorMod(h, int64(r.routingShards))) / factor
}

// ShardFor is the shard of a document with the given _id and routing value
// (generateShardId).
func (idx *Index) ShardFor(id, routing string) int {
	return idx.shardRouting().shardFor(id, routing)
}

// ShardForExplicitRouting uses the supplied routing value even when it is empty.
func (idx *Index) ShardForExplicitRouting(id, routing string) int {
	return idx.shardRouting().shardForExplicitRouting(id, routing)
}

func (r shardRouting) shardFor(id, routing string) int {
	if routing == "" {
		routing = id
	}
	return r.shardForExplicitRouting(id, routing)
}

func (r shardRouting) shardForExplicitRouting(id, routing string) int {
	offset := 0
	if p := r.partitionSize; p > 1 {
		offset = int(floorMod(int64(murmur3.HashRouting(id)), int64(p)))
	}
	return r.shardForRouting(routing, offset)
}

// DocShard is the shard that holds document id.
func (idx *Index) DocShard(id string) int {
	return idx.ShardFor(id, idx.Routing[id])
}

// PrepareDocShard binds the routing settings for repeated lookups in one view.
func (idx *Index) PrepareDocShard() func(string) int {
	routing := idx.shardRouting()
	return func(id string) int { return routing.shardFor(id, idx.Routing[id]) }
}

// RoutingShards lists the shards a search with this routing value reaches:
// one per partition offset.
func (idx *Index) RoutingShards(routing string) []int {
	plan := idx.shardRouting()
	var out []int
	seen := map[int]bool{}
	for off := 0; off < plan.partitionSize; off++ {
		if s := plan.shardForRouting(routing, off); !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

type shardCountsCache struct {
	mu         sync.Mutex
	generation searchCacheGeneration
	routing    shardRouting
	counts     []int
}

// SearchShardCounts returns immutable live document counts for the current
// search view. The caller holds the index state lock and has entered the view.
func (idx *Index) SearchShardCounts() []int {
	routing := idx.shardRouting()
	cache := &idx.shardCounts
	cache.mu.Lock()
	defer cache.mu.Unlock()
	gen := idx.searchCacheGeneration()
	if cache.counts != nil && cache.generation == gen && cache.routing == routing {
		return cache.counts
	}
	counts := make([]int, max(1, routing.shards))
	for _, id := range idx.Order {
		if _, live := idx.Docs[id]; live {
			shard := routing.shardFor(id, idx.Routing[id])
			if shard >= len(counts) {
				counts = append(counts, make([]int, shard+1-len(counts))...)
			}
			counts[shard]++
		}
	}
	cache.generation, cache.routing, cache.counts = gen, routing, counts
	return counts
}
