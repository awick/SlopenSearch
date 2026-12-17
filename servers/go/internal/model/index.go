// Package model is the domain layer: the cluster state (State) with its
// indices (Index: metadata, settings, mappings, documents and their versions)
// and data streams, plus the accessors that need nothing but that data.
package model

import (
	"sync"
	"time"

	"slopensearch/internal/settings"
)

// Index is one index: metadata, mappings, settings and the documents with
// their versions, sequence numbers and indexed values.
type Index struct {
	// Mu guards this index's mutable state when callers hold Server.mu.RLock().
	// Lock order: always acquire Server.mu before Index.Mu, and multiple
	// Index.Mu locks in ascending Name order.
	Mu sync.RWMutex

	Name           string
	UUID           string
	CreationDate   int64
	Mappings       map[string]any
	Settings       map[string]any // canonical flat form, keys prefixed "index."
	Docs           map[string]map[string]any
	Order          []string
	FieldTypes     map[string]string
	Closed         bool
	Aliases        map[string]map[string]any
	MappingVersion int64
	Pending        map[string]map[string]any // indexed but not yet refreshed (search_interval=-1)
	Routing        map[string]string         // doc id -> routing value
	SegGen         int64
	Deletes        int64
	DataStream     string // non-empty when this index backs a data stream
	Verified       bool
	IndexTotal     int64
	DeleteTotal    int64
	ForceMerged    bool
	DocValues      map[string]DocFieldValues // doc id -> compact field path -> indexed values
	DocIgnored     map[string][]string       // doc id -> ignored (malformed) fields
	RawDocs        map[string][]byte         // doc id -> original _source bytes
	CompactDocs    map[string][]byte         // doc id -> compact JSON _source bytes when Docs[id] is nil
	Versions          map[string]int64
	SeqNos            map[string]int64
	PrimaryTerms      map[string]int64
	ShardPrimaryTerms map[int]int64
	NextSeq           int64

	DVGen        uint64 // bumped whenever DocValues changes; validates derived caches
	postings     fieldPostingsCache
	shardCounts  shardCountsCache
	numericSort  numericSortCache
	termOrdinals termOrdinalCache
	geoIndex     geoIndexCache
	numericRange numericRangeCache
	knnIndex     knnIndexCache

	Stale map[string]*DocState // last refreshed versions of documents written since (visibility.go)

	pendingSince time.Time // when unrefreshed writes were first seen (refresh.go)
	refreshGen   uint64    // bumped by every refresh (visibility.go)

	// Incremental WAL tracking: records doc IDs written/deleted since the last
	// journal persist so storage.Persist() runs in O(changed) instead of O(N).
	walDirtyDocs     map[string]struct{}
	walDirtySeqCount int64
	walOrderRebuilt  bool
}

// NewIndex returns an empty index with every map allocated.
func NewIndex(name string) *Index {
	idx := &Index{
		Name:       name,
		Mappings:   map[string]any{},
		Settings:   map[string]any{},
		Docs:       map[string]map[string]any{},
		FieldTypes: map[string]string{},
		Aliases:    map[string]map[string]any{},
	}
	idx.EnsureDocState()
	return idx
}

// EnsureDocState allocates the per-document maps that are still nil.
func (idx *Index) EnsureDocState() {
	if idx.Versions == nil {
		idx.Versions = map[string]int64{}
	}
	if idx.SeqNos == nil {
		idx.SeqNos = map[string]int64{}
	}
	if idx.PrimaryTerms == nil {
		idx.PrimaryTerms = map[string]int64{}
	}
	if idx.Pending == nil {
		idx.Pending = map[string]map[string]any{}
	}
	if idx.RawDocs == nil {
		idx.RawDocs = map[string][]byte{}
	}
	if idx.Routing == nil {
		idx.Routing = map[string]string{}
	}
}

// ShardPrimaryTerm returns the current primary term for shard (default 1).
func (idx *Index) ShardPrimaryTerm(shard int) int64 {
	if idx.ShardPrimaryTerms != nil {
		if t := idx.ShardPrimaryTerms[shard]; t > 0 {
			return t
		}
	}
	return 1
}

// BumpShardPrimaryTerm increments and returns the primary term for shard.
func (idx *Index) BumpShardPrimaryTerm(shard int) int64 {
	if idx.ShardPrimaryTerms == nil {
		idx.ShardPrimaryTerms = map[int]int64{}
	}
	next := idx.ShardPrimaryTerm(shard) + 1
	idx.ShardPrimaryTerms[shard] = next
	return next
}

// MarkWalDoc notes that document id was written or deleted so storage can
// journal only modified documents instead of scanning the entire index.
func (idx *Index) MarkWalDoc(id string) {
	if idx.walDirtyDocs == nil {
		idx.walDirtyDocs = map[string]struct{}{}
	}
	idx.walDirtyDocs[id] = struct{}{}
	idx.walDirtySeqCount++
}

// MarkWalOrderRebuilt notes that idx.Order was modified non-append-only.
func (idx *Index) MarkWalOrderRebuilt() {
	idx.walOrderRebuilt = true
}

// TakeWalDirty returns and resets the incremental WAL dirty state.
func (idx *Index) TakeWalDirty() (docs map[string]struct{}, seqCount int64, orderRebuilt bool) {
	docs = idx.walDirtyDocs
	seqCount = idx.walDirtySeqCount
	orderRebuilt = idx.walOrderRebuilt
	idx.walDirtyDocs = nil
	idx.walDirtySeqCount = 0
	idx.walOrderRebuilt = false
	return docs, seqCount, orderRebuilt
}

// Hidden reports the index.hidden setting.
func (idx *Index) Hidden() bool { return idx.boolSetting("hidden") }

// Blocked reports whether the index.blocks.<name> block is set.
func (idx *Index) Blocked(name string) bool { return idx.boolSetting("blocks." + name) }

func (idx *Index) boolSetting(key string) bool {
	v, ok := settings.Find(idx.Settings, key)
	if !ok {
		return false
	}
	return settings.ValueString(v) == "true"
}

// RefreshDisabled reports refresh_interval -1: documents become searchable
// only on an explicit refresh.
func (idx *Index) RefreshDisabled() bool {
	v, ok := settings.Find(idx.Settings, "refresh_interval")
	if !ok {
		return false
	}
	return settings.ValueString(v) == "-1"
}

// NumShards is index.number_of_shards (default 1).
func (idx *Index) NumShards() int {
	if v, ok := settings.Int(idx.Settings, "number_of_shards"); ok {
		return v
	}
	return 1
}

// NumReplicas is index.number_of_replicas (default 1).
func (idx *Index) NumReplicas() int {
	if v, ok := settings.Int(idx.Settings, "number_of_replicas"); ok {
		return v
	}
	return 1
}
