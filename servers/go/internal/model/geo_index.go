package model

import (
	"math"
	"slices"
	"sort"
	"sync"
)

// GeoPoint is a compact, pointer-free representation of a geo_point value
// stored in Index.DocValues (16 bytes vs ~300 bytes for map[string]any).
type GeoPoint struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// GeoPointEntry is one indexed geo_point value in a search view.
type GeoPointEntry struct {
	Lat     float64
	Lon     float64
	Ordinal int
	ID      string
}

// GeoPointIndex holds all geo_point values of one field sorted by latitude
// so geo_distance and geo_bounding_box queries can narrow candidates via
// binary search instead of scanning every document.
type GeoPointIndex struct {
	entries []GeoPointEntry
}

// QueryBox returns postings in document order for all documents that have at
// least one geo_point inside [south, north] x [west, east]. If west > east
// (crossing the antimeridian), longitude matches lon >= west || lon <= east.
func (g *GeoPointIndex) QueryBox(south, north, west, east float64) []Posting {
	if g == nil || len(g.entries) == 0 || south > north {
		return nil
	}
	lo := sort.Search(len(g.entries), func(i int) bool {
		return g.entries[i].Lat >= south
	})
	if lo >= len(g.entries) {
		return nil
	}
	wrap := west > east
	checkLon := west > -180.0 || east < 180.0
	var out []Posting
	for i := lo; i < len(g.entries); i++ {
		e := g.entries[i]
		if e.Lat > north {
			break
		}
		if checkLon {
			if wrap {
				if e.Lon < west && e.Lon > east {
					continue
				}
			} else if e.Lon < west || e.Lon > east {
				continue
			}
		}
		out = append(out, Posting{Ordinal: e.Ordinal, ID: e.ID})
	}
	if len(out) <= 1 {
		return out
	}
	slices.SortFunc(out, func(a, b Posting) int {
		return a.Ordinal - b.Ordinal
	})
	// Deduplicate multi-valued geo_point documents.
	dst := out[:1]
	for _, p := range out[1:] {
		if p.Ordinal != dst[len(dst)-1].Ordinal {
			dst = append(dst, p)
		}
	}
	return dst
}

type geoIndexCache struct {
	mu         sync.Mutex
	generation searchCacheGeneration
	fields     map[string]*GeoPointIndex
}

// FieldGeoIndex builds or reuses a sorted geo_point index for one field in the
// current search view. extract parses each raw doc value into (lat, lon, ok).
func (idx *Index) FieldGeoIndex(field string, extract func(any) (float64, float64, bool)) *GeoPointIndex {
	if idx.DVGen&snapshotGenerationMask != 0 || (idx.HasStale() && idx.DVGen&searchViewGenerationMask == 0) {
		return nil
	}
	cache := &idx.geoIndex
	cache.mu.Lock()
	defer cache.mu.Unlock()
	gen := idx.searchCacheGeneration()
	if cache.fields == nil || cache.generation != gen {
		cache.generation = gen
		cache.fields = make(map[string]*GeoPointIndex)
	}
	if g, ok := cache.fields[field]; ok {
		return g
	}
	if len(cache.fields) >= 4 {
		clear(cache.fields)
	}
	entries := make([]GeoPointEntry, 0, len(idx.Order))
	for pos, id := range idx.Order {
		if _, live := idx.Docs[id]; !live {
			continue
		}
		if _, pending := idx.Pending[id]; pending {
			continue
		}
		for _, v := range idx.DocValues[id][field] {
			lat, lon, ok := extract(v)
			if !ok || math.IsNaN(lat) || math.IsNaN(lon) {
				continue
			}
			entries = append(entries, GeoPointEntry{Lat: lat, Lon: lon, Ordinal: pos, ID: id})
		}
	}
	slices.SortFunc(entries, func(a, b GeoPointEntry) int {
		if a.Lat < b.Lat {
			return -1
		}
		if a.Lat > b.Lat {
			return 1
		}
		return a.Ordinal - b.Ordinal
	})
	g := &GeoPointIndex{entries: entries}
	cache.fields[field] = g
	return g
}
