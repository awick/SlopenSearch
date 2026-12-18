package mapping

// boolParams are mapping parameters OpenSearch parses as booleans; it accepts
// the strings "true" and "false" for them and stores real booleans.
var boolParams = map[string]bool{
	"enabled": true, "index": true, "doc_values": true, "store": true, "norms": true,
	"coerce": true, "ignore_malformed": true, "eager_global_ordinals": true,
	"index_phrases": true, "ignore_z_value": true, "include_in_parent": true,
	"include_in_root": true, "date_detection": true, "numeric_detection": true,
	"positive_score_impact": true, "split_queries_on_whitespace": true, "required": true,
}

// NormalizeMapping rewrites a mappings tree in place the way OpenSearch parses
// it: "true"/"false" strings of boolean parameters become booleans, and a
// copy_to given as one string becomes a list. _meta is left alone. Field
// definitions are objects, so a field named like a parameter is not touched.
func NormalizeMapping(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if k == "_meta" || k == "script" {
				continue
			}
			if s, ok := val.(string); ok {
				if boolParams[k] && (s == "true" || s == "false") {
					t[k] = s == "true"
				} else if k == "copy_to" {
					t[k] = []any{s}
				}
				continue
			}
			NormalizeMapping(val)
		}
	case []any:
		for _, e := range t {
			NormalizeMapping(e)
		}
	}
}
