package search

import (
	"cmp"
	"math"
	"strings"

	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

type preparedNumericSort struct {
	column       *model.NumericSortColumn
	floating     bool
	date         bool
	dateAfter    int64
	hasDateAfter bool
	numAfterInt  int64
	numAfterFlt  float64
	hasNumAfter  bool
}

func (s *preparedNumericSort) compareAfter(bits uint64) (int, bool) {
	switch {
	case s.date:
		return cmp.Compare(int64(bits), s.dateAfter), s.hasDateAfter
	case !s.hasNumAfter:
		return 0, false
	case !s.floating:
		return cmp.Compare(int64(bits), s.numAfterInt), true
	}
	value := math.Float64frombits(bits)
	switch {
	case value < s.numAfterFlt:
		return -1, true
	case value > s.numAfterFlt:
		return 1, true
	default:
		return 0, true
	}
}

// PrepareNumericSortColumns enables shared sort values for the ordinary
// single-index paged search. Selective queries keep the per-hit lookup.
func PrepareNumericSortColumns(idx *model.Index, specs []SortSpec, after []any, hits int) {
	if hits < max(512, len(idx.Order)/4) {
		return
	}
	preparedCount := 0
	for i := range specs {
		sp := &specs[i]
		if strings.HasPrefix(sp.Field, "_") || sp.NestedPath != "" || sp.HasMissing || sp.NumericType != "" ||
			sp.Unmapped != "" || fieldUnderNested(idx, sp.Field) {
			continue
		}
		def, _ := mapping.FieldDef(idx, sp.Field)
		ft, _ := def["type"].(string)
		floating, numeric := ordinalNumericType(ft)
		if !numeric {
			continue
		}
		column := idx.SortNumericColumn(sp.Field, floating)
		if column == nil {
			continue
		}
		prepared := &preparedNumericSort{
			column:   column,
			floating: floating,
			date:     ft == "date" || ft == "date_nanos",
		}
		if i < len(after) && after[i] != nil {
			if prepared.date {
				prepared.dateAfter, prepared.hasDateAfter = mapping.DateMillis(idx, sp.Field, ft, after[i])
			} else if floating {
				if f, ok := jsonv.ToFloat(after[i]); ok && !math.IsNaN(f) {
					prepared.numAfterFlt = f
					prepared.hasNumAfter = true
				}
			} else {
				if n, ok := jsonv.ToInt64(after[i]); ok {
					prepared.numAfterInt = n
					prepared.hasNumAfter = true
				}
			}
		}
		sp.numeric = prepared
		preparedCount++
		if preparedCount == 4 {
			break
		}
	}
}

func ordinalNumericType(ft string) (floating, numeric bool) {
	switch ft {
	case "byte", "short", "integer", "long", "date", "date_nanos":
		return false, true
	case "float", "double", "half_float", "scaled_float":
		return true, true
	default:
		return false, false
	}
}
