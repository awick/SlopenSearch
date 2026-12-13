package search

import (
	"strings"

	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

type preparedNumericSort struct {
	column       *model.NumericSortColumn
	date         bool
	dateAfter    int64
	hasDateAfter bool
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
		prepared := &preparedNumericSort{column: column, date: ft == "date" || ft == "date_nanos"}
		if prepared.date && i < len(after) {
			prepared.dateAfter, prepared.hasDateAfter = mapping.DateMillis(idx, sp.Field, ft, after[i])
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
