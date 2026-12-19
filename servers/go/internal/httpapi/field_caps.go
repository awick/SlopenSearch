package httpapi

import (
	"net/http"
	"slices"
	"sort"
	"strings"
	"unicode/utf16"

	"slopensearch/internal/apierr"
	"slopensearch/internal/mapping"
	"slopensearch/internal/wildcard"
)

func fieldCapsCollect(props map[string]any, prefix string, out map[string]map[string]any) {
	for name, raw := range props {
		def, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		out[path] = def
		if fields, ok := def["fields"].(map[string]any); ok {
			for fname, fraw := range fields {
				if fdef, ok := fraw.(map[string]any); ok {
					out[path+"."+fname] = fdef
				}
			}
		}
		if sub, ok := def["properties"].(map[string]any); ok {
			fieldCapsCollect(sub, path, out)
		}
	}
}

func fieldCapsMetadata() map[string]map[string]any {
	return map[string]map[string]any{
		"_data_stream_timestamp": {"type": "_data_stream_timestamp", "index": false, "doc_values": false},
		"_doc_count":             {"type": "long", "index": false, "doc_values": false},
		"_feature":               {"type": "_feature", "index": false, "doc_values": false},
		"_field_names":           {"type": "_field_names", "doc_values": false},
		"_id":                    {"type": "_id"},
		"_ignored":               {"type": "_ignored", "doc_values": false},
		"_index":                 {"type": "_index"},
		"_nested_path":           {"type": "_nested_path", "doc_values": false},
		"_routing":               {"type": "_routing", "doc_values": false},
		"_seq_no":                {"type": "_seq_no"},
		"_source":                {"type": "_source", "index": false, "doc_values": false},
		"_version":               {"type": "_version", "index": false, "doc_values": false},
	}
}

func fieldCapsType(def map[string]any) string {
	if t, ok := def["type"].(string); ok && t != "" {
		return t
	}
	return "object"
}

func fieldCapsFlags(ftype string, def map[string]any) (bool, bool) {
	searchable, aggregatable := true, true
	switch ftype {
	case "object", "nested", "unmapped":
		searchable, aggregatable = false, false
	case "text":
		aggregatable, _ = def["fielddata"].(bool)
	case "match_only_text", "search_as_you_type":
		aggregatable = false
	}
	if v, ok := def["index"].(bool); ok && !v {
		searchable = false
	}
	if v, ok := def["doc_values"].(bool); ok && !v {
		aggregatable = false
	}
	return searchable, aggregatable
}

func fieldCapsFields(r *http.Request) []string {
	raw := r.URL.Query()["fields"]
	out := []string{}
	seen := map[string]bool{}
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			part = strings.TrimSpace(part)
			if part != "" && !seen[part] {
				seen[part] = true
				out = append(out, part)
			}
		}
	}
	return out
}

type fieldCapsGroup struct {
	indices         []string
	nonSearchable   []string
	nonAggregatable []string
	meta            map[string]map[string]struct{}
}

func (s *Server) handleFieldCaps(w http.ResponseWriter, r *http.Request, indexSpec string) {
	if s.handleCCSFieldCaps(w, r, indexSpec) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w, r, "GET", "POST")
		return
	}
	requested := fieldCapsFields(r)
	if len(requested) == 0 {
		writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "specified fields can't be null or empty"})
		return
	}
	includeUnmapped := r.URL.Query().Get("include_unmapped") == "true"
	defer s.lockAllIndicesRead()()
	indices, apiErr := s.resolveIndices(indexSpec, resolveOpts{missing404: true, wildcardClosed: true})
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	names := []any{}
	perIndex := []map[string]map[string]any{}
	union := map[string]bool{}
	metadata := fieldCapsMetadata()
	for _, idx := range indices {
		names = append(names, idx.Name)
		defs := map[string]map[string]any{}
		if props, ok := idx.Mappings["properties"].(map[string]any); ok {
			fieldCapsCollect(props, "", defs)
		}
		for k, v := range metadata {
			defs[k] = v
		}
		perIndex = append(perIndex, defs)
		for name := range defs {
			union[name] = true
		}
	}
	selected := map[string]bool{}
	for _, pat := range requested {
		if strings.ContainsRune(pat, '*') {
			for name := range union {
				if wildcard.Match(pat, name) {
					selected[name] = true
				}
			}
		} else if union[pat] {
			selected[pat] = true
		}
	}
	fieldsOut := map[string]any{}
	for field := range selected {
		groups := map[string]*fieldCapsGroup{}
		for i, idx := range indices {
			defs := perIndex[i]
			def, ok := defs[field]
			if fieldCapsType(def) == "alias" {
				def, ok = defs[mapping.ResolveAliasField(idx, field)]
			}
			if !ok {
				if !includeUnmapped {
					continue
				}
				def = map[string]any{"type": "unmapped"}
			}
			ftype := fieldCapsType(def)
			searchable, aggregatable := fieldCapsFlags(ftype, def)
			group := groups[ftype]
			if group == nil {
				group = &fieldCapsGroup{}
				groups[ftype] = group
			}
			group.indices = append(group.indices, idx.Name)
			if !searchable {
				group.nonSearchable = append(group.nonSearchable, idx.Name)
			}
			if !aggregatable {
				group.nonAggregatable = append(group.nonAggregatable, idx.Name)
			}
			meta, _ := def["meta"].(map[string]any)
			for key, raw := range meta {
				value, ok := raw.(string)
				if !ok {
					continue
				}
				if group.meta == nil {
					group.meta = map[string]map[string]struct{}{}
				}
				if group.meta[key] == nil {
					group.meta[key] = map[string]struct{}{}
				}
				group.meta[key][value] = struct{}{}
			}
		}
		out := map[string]any{}
		for ftype, group := range groups {
			entry := map[string]any{
				"type":         ftype,
				"searchable":   len(group.nonSearchable) == 0,
				"aggregatable": len(group.nonAggregatable) == 0,
			}
			if len(groups) > 1 {
				sort.Strings(group.indices)
				entry["indices"] = group.indices
			}
			if len(group.nonSearchable) > 0 && len(group.nonSearchable) < len(group.indices) {
				sort.Strings(group.nonSearchable)
				entry["non_searchable_indices"] = group.nonSearchable
			}
			if len(group.nonAggregatable) > 0 && len(group.nonAggregatable) < len(group.indices) {
				sort.Strings(group.nonAggregatable)
				entry["non_aggregatable_indices"] = group.nonAggregatable
			}
			if len(group.meta) > 0 {
				meta := make(map[string][]string, len(group.meta))
				for key, set := range group.meta {
					values := make([]string, 0, len(set))
					for value := range set {
						values = append(values, value)
					}
					slices.SortFunc(values, func(a, b string) int {
						return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
					})
					meta[key] = values
				}
				entry["meta"] = meta
			}
			out[ftype] = entry
		}
		fieldsOut[field] = out
	}
	writeJSON(w, 200, map[string]any{"indices": names, "fields": fieldsOut})
}
