package search

import (
	"math"
	"reflect"
	"strings"
	"unsafe"

	"slopensearch/internal/apierr"
	"slopensearch/internal/javafmt"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

type fieldFactorKey struct {
	index *model.Index
	spec  unsafe.Pointer
}

type preparedFieldFactor struct {
	field, resolved, modifier      string
	factor, missing                float64
	hasMissing, missingSet, mapped bool
	column                         *model.NumericSortColumn
}

func parseFieldFactor(idx *model.Index, spec map[string]any) *preparedFieldFactor {
	field, _ := spec["field"].(string)
	modifier, _ := spec["modifier"].(string)
	factor, ok := jsonv.ToFloat(spec["factor"])
	if !ok {
		factor = 1
	}
	missing, hasMissing := jsonv.ToFloat(spec["missing"])
	_, missingSet := spec["missing"]
	_, mapped := mapping.FieldDef(idx, field)
	return &preparedFieldFactor{field: field, resolved: mapping.ResolveAliasField(idx, field),
		modifier: modifier, factor: factor, missing: missing, hasMissing: hasMissing, missingSet: missingSet, mapped: mapped}
}

func (p *QueryPlan) fieldFactor(idx *model.Index, spec map[string]any) *preparedFieldFactor {
	if p == nil {
		return parseFieldFactor(idx, spec)
	}
	key := fieldFactorKey{idx, reflect.ValueOf(spec).UnsafePointer()}
	if prepared := p.fieldFactors[key]; prepared != nil {
		return prepared
	}
	prepared := parseFieldFactor(idx, spec)
	if p.fieldFactors == nil {
		p.fieldFactors = make(map[fieldFactorKey]*preparedFieldFactor)
	}
	p.fieldFactors[key] = prepared
	return prepared
}

// PrepareFieldScoreColumn enables ordinal-based reading for a dense
// field_value_factor search. Other searches use the prepared field lookup.
func (p *QueryPlan) PrepareFieldScoreColumn(idx *model.Index, query map[string]any) {
	if len(query) != 1 || len(idx.Order) < 512 {
		return
	}
	body, _ := query["function_score"].(map[string]any)
	inner, _ := body["query"].(map[string]any)
	if len(inner) != 1 || inner["match_all"] == nil || body["functions"] != nil || body["function"] != nil {
		return
	}
	spec, _ := body["field_value_factor"].(map[string]any)
	if spec == nil {
		return
	}
	prepared := p.fieldFactor(idx, spec)
	field := prepared.resolved
	if field != prepared.field || strings.HasPrefix(field, "_") || fieldUnderNested(idx, field) {
		return
	}
	def, _ := mapping.FieldDef(idx, field)
	ft, _ := def["type"].(string)
	if floating, numeric := ordinalNumericType(ft); numeric {
		prepared.column = idx.SortNumericColumn(field, floating)
	}
}

func (f *preparedFieldFactor) score(c *QueryCtx) (float64, *apierr.Error) {
	var value float64
	var present, handled bool
	if f.column != nil && c.vals.IsNil() && c.NestedRoot == nil {
		value, present, handled = f.column.FloatValue(c.docOrdinal - 1)
	}
	if !handled {
		if vals, ok := c.valuesResolved(f.field, f.resolved); ok && len(vals) > 0 {
			var numeric bool
			value, numeric = jsonv.ToFloat(vals[0])
			if !numeric {
				return 0, functionScoreFailure("fvf_unmapped",
					"Unable to find a field mapper for field ["+f.field+"]. No 'missing' value defined.")
			}
			present = true
		}
	}
	if !present {
		if !f.hasMissing {
			if !f.mapped && !f.missingSet {
				return 0, functionScoreFailure("fvf_unmapped",
					"Unable to find a field mapper for field ["+f.field+"]. No 'missing' value defined.")
			}
			return 0, functionScoreFailure("fvf_missing", "Missing value for field ["+f.field+"]")
		}
		value = f.missing
	}
	result := value * f.factor
	switch f.modifier {
	case "log":
		result = math.Log10(result)
	case "log1p":
		result = math.Log10(1 + result)
	case "log2p":
		result = math.Log10(2 + result)
	case "ln":
		result = math.Log(result)
	case "ln1p":
		result = math.Log(1 + result)
	case "ln2p":
		result = math.Log(2 + result)
	case "square":
		result = result * result
	case "sqrt":
		result = math.Sqrt(result)
	case "reciprocal":
		result = 1 / result
	}
	if result < 0 || math.IsNaN(result) {
		reason := "field value function must not produce negative scores, but got: [" +
			javafmt.Double(result) + "] for field value: [" + javafmt.Double(value) +
			"]; consider using log1p or log2p instead of log to avoid negative scores"
		return 0, functionScoreFailure("fvf_log", reason)
	}
	return result, nil
}
