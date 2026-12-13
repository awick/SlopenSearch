package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/search"
)

type shardFilter struct {
	active  bool
	allowed map[*model.Index]map[int]bool
	total   int
}

func newShardFilter(r *http.Request, indices []*model.Index) *shardFilter {
	routing := r.URL.Query().Get("routing")
	pref := r.URL.Query().Get("preference")
	f := &shardFilter{active: false, allowed: map[*model.Index]map[int]bool{}}
	if routing != "" {
		f.active = true
		for _, idx := range indices {
			set := map[int]bool{}
			for _, part := range strings.Split(routing, ",") {
				if part == "" {
					continue
				}
				for _, sh := range idx.RoutingShards(part) {
					set[sh] = true
				}
			}
			f.allowed[idx] = set
		}
	} else if strings.HasPrefix(pref, "_shards:") {
		f.active = true
		spec := strings.TrimPrefix(pref, "_shards:")
		for _, idx := range indices {
			set := map[int]bool{}
			for _, part := range strings.Split(spec, ",") {
				n, err := strconv.Atoi(strings.TrimSpace(part))
				if err == nil && n >= 0 && n < idx.NumShards() {
					set[n] = true
				}
			}
			f.allowed[idx] = set
		}
	}
	if !f.active {
		return nil
	}
	for _, idx := range indices {
		f.total += len(f.allowed[idx])
	}
	return f
}

func (f *shardFilter) allowsShard(idx *model.Index, shard int) bool {
	if f == nil {
		return true
	}
	return f.allowed[idx][shard]
}

func (f *shardFilter) allows(idx *model.Index, id string) bool {
	if f == nil {
		return true
	}
	return f.allowsShard(idx, idx.DocShard(id))
}

func prepareShardScore(idx *model.Index, query map[string]any, dfs bool) func(string) float64 {
	shards := idx.NumShards()
	if shards <= 1 {
		return nil
	}
	field, text := "", ""
	if m, ok := query["match"].(map[string]any); ok {
		for f, raw := range m {
			field = f
			text, _ = search.QueryText(raw)
		}
	} else if m, ok := query["match_phrase"].(map[string]any); ok {
		for f, raw := range m {
			field = f
			text, _ = search.QueryText(raw)
		}
	}
	if field == "" {
		return nil
	}
	tokens := mapping.Analyze(text)
	if len(tokens) == 0 {
		return nil
	}
	var multipliers []float64
	docShard := idx.PrepareDocShard()
	return func(id string) float64 {
		if multipliers == nil {
			multipliers = shardScoreMultipliers(idx, field, tokens, shards, dfs, docShard)
		}
		if dfs {
			return multipliers[0]
		}
		return multipliers[docShard(id)]
	}
}

func shardScoreMultipliers(idx *model.Index, field string, tokens []string, shards int, dfs bool, docShard func(string) int) []float64 {
	if postings, indexed := search.TextTermCandidates(idx, field, tokens); indexed {
		counts := idx.SearchShardCounts()
		if dfs {
			total := 0
			for _, count := range counts {
				total += count
			}
			return []float64{shardScoreMultiplier(total, len(postings))}
		}
		matches := make([]int, len(counts))
		for _, posting := range postings {
			matches[docShard(posting.ID)]++
		}
		multipliers := make([]float64, len(counts))
		for i, count := range counts {
			multipliers[i] = shardScoreMultiplier(count, matches[i])
		}
		return multipliers
	}

	type counts struct{ docs, matches int }
	groups := make([]counts, shards)
	for _, did := range idx.Order {
		doc, live := idx.DocSource(did)
		if !live {
			continue
		}
		group := 0
		if !dfs {
			group = docShard(did)
			if group >= len(groups) {
				groups = append(groups, make([]counts, group+1-len(groups))...)
			}
		}
		groups[group].docs++
		qc := search.NewQueryCtxForDoc(idx, did, doc)
		vals, present := qc.Values(field)
		if !present {
			continue
		}
		found := false
		for _, v := range vals {
			s, _ := jsonv.ScalarString(v)
			for _, tok := range qc.AnalyzeDocField(field, s) {
				for _, want := range tokens {
					if tok == want {
						found = true
					}
				}
			}
		}
		if found {
			groups[group].matches++
		}
	}
	multipliers := make([]float64, len(groups))
	for i, count := range groups {
		multipliers[i] = shardScoreMultiplier(count.docs, count.matches)
	}
	return multipliers
}

func shardScoreMultiplier(docs, matches int) float64 {
	if matches == 0 {
		return 1
	}
	return float64(docs) / float64(matches)
}
