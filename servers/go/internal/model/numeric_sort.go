package model

import (
	"math"
	"sync"

	"slopensearch/internal/jsonv"
)

// NumericSortColumn stores the single numeric values in one search view by
// document ordinal. Values requiring regular sort handling are marked invalid.
type NumericSortColumn struct {
	values      []uint64
	status      []uint8
	floating    bool
	hasFallback bool
}

// AllSingle reports whether every document in the column is either missing or
// a single numeric value (no fallback/multi-valued entries).
func (c *NumericSortColumn) AllSingle() bool {
	return c != nil && !c.hasFallback
}

const (
	sortMissing uint8 = iota
	sortSingle
	sortFallback
)

// Value returns a value, whether it exists, and whether the column handled it.
func (c *NumericSortColumn) Value(ordinal int) (any, bool, bool) {
	if ordinal < 0 || ordinal >= len(c.values) || c.status[ordinal] == sortFallback {
		return nil, false, false
	}
	if c.status[ordinal] == sortMissing {
		return nil, false, true
	}
	if c.floating {
		return math.Float64frombits(c.values[ordinal]), true, true
	}
	return int64(c.values[ordinal]), true, true
}

// FloatValue returns the same value as Value, widened to a floating point number.
func (c *NumericSortColumn) FloatValue(ordinal int) (float64, bool, bool) {
	if ordinal < 0 || ordinal >= len(c.values) || c.status[ordinal] == sortFallback {
		return 0, false, false
	}
	if c.status[ordinal] == sortMissing {
		return 0, false, true
	}
	if c.floating {
		return math.Float64frombits(c.values[ordinal]), true, true
	}
	return float64(int64(c.values[ordinal])), true, true
}

// RawBits returns the raw uint64 representation (int64 bits when !floating,
// IEEE-754 float64 bits when floating), whether a value is present, and whether
// the column handled this document.
func (c *NumericSortColumn) RawBits(ordinal int) (uint64, bool, bool) {
	if ordinal < 0 || ordinal >= len(c.values) || c.status[ordinal] == sortFallback {
		return 0, false, false
	}
	if c.status[ordinal] == sortMissing {
		return 0, false, true
	}
	return c.values[ordinal], true, true
}

// ForEachRawEqual visits the ordinals of single values equal to bits, in index
// order. The caller handles document visibility.
func (c *NumericSortColumn) ForEachRawEqual(bits uint64, visit func(int32)) {
	for ordinal, value := range c.values {
		if value == bits && c.status[ordinal] == sortSingle {
			visit(int32(ordinal))
		}
	}
}

type numericSortKey struct {
	field    string
	floating bool
}

type numericSortCache struct {
	mu         sync.Mutex
	generation searchCacheGeneration
	fields     map[numericSortKey]*NumericSortColumn
}

// SortNumericColumn prepares compact sort values. The caller has entered the
// search view and holds the index state lock.
func (idx *Index) SortNumericColumn(field string, floating bool) *NumericSortColumn {
	if len(idx.Order) > 2_000_000 || idx.DVGen&snapshotGenerationMask != 0 ||
		(idx.HasStale() && idx.DVGen&searchViewGenerationMask == 0) {
		return nil
	}
	cache := &idx.numericSort
	cache.mu.Lock()
	defer cache.mu.Unlock()
	gen := idx.searchCacheGeneration()
	if cache.fields == nil || cache.generation != gen {
		cache.generation = gen
		cache.fields = make(map[numericSortKey]*NumericSortColumn)
	}
	key := numericSortKey{field, floating}
	if column, exists := cache.fields[key]; exists {
		return column
	}
	if len(cache.fields) >= 16 {
		clear(cache.fields)
	}
	column := &NumericSortColumn{values: make([]uint64, len(idx.Order)), status: make([]uint8, len(idx.Order)), floating: floating}
	for i, id := range idx.Order {
		val, present, single := idx.DocValues[id].Single(field)
		if !present {
			continue
		}
		if single {
			switch v := val.(type) {
			case int64:
				if !floating {
					column.values[i], column.status[i] = uint64(v), sortSingle
					continue
				}
			case float64:
				if floating {
					column.values[i], column.status[i] = math.Float64bits(v), sortSingle
					continue
				}
			case jsonv.Float:
				if floating && !math.IsInf(float64(v), 0) && !math.IsNaN(float64(v)) {
					column.values[i], column.status[i] = math.Float64bits(float64(v)), sortSingle
					continue
				}
			}
		}
		column.status[i] = sortFallback
		column.hasFallback = true
	}
	cache.fields[key] = column
	return column
}
