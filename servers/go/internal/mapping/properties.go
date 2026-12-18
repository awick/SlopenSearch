package mapping

// EnsureProperties returns the properties of a mapping, adding an empty one.
func EnsureProperties(mappings map[string]any) map[string]any {
	props, ok := mappings["properties"].(map[string]any)
	if !ok {
		props = map[string]any{}
		mappings["properties"] = props
	}
	return props
}

// ResponseMappings is an index's mappings as GET returns them: never nil, and
// without an empty top-level properties object, which OpenSearch leaves out.
func ResponseMappings(mappings map[string]any) map[string]any {
	if mappings == nil {
		return map[string]any{}
	}
	if props, ok := mappings["properties"].(map[string]any); ok && len(props) == 0 {
		out := make(map[string]any, len(mappings)-1)
		for k, v := range mappings {
			if k != "properties" {
				out[k] = v
			}
		}
		return out
	}
	return mappings
}
