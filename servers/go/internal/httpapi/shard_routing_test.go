package httpapi

import (
	"slices"
	"strconv"
	"testing"

	"slopensearch/internal/model"
)

func TestShardScoreForExistingRoutingConfiguration(t *testing.T) {
	idx := &model.Index{
		Settings: map[string]any{"number_of_shards": 2, "number_of_routing_shards": 3},
		Docs:     map[string]map[string]any{}, DocValues: map[string]model.DocFieldValues{},
	}
	for n := range 100 {
		id := strconv.Itoa(n)
		if idx.DocShard(id) != 2 {
			continue
		}
		idx.Order = append(idx.Order, id)
		idx.Docs[id] = map[string]any{}
		if len(idx.Order) == 1 {
			idx.DocValues[id] = model.DocFieldValuesFromMap(map[string][]any{"tag": {"red"}})
		} else {
			idx.DocValues[id] = model.DocFieldValuesFromMap(map[string][]any{"tag": {"blue"}})
			break
		}
	}
	if len(idx.Order) != 2 {
		t.Fatal("fixture needs two documents on the same routing shard")
	}
	score := prepareShardScore(idx, map[string]any{"match": map[string]any{"tag": "red"}}, false)
	if got := score(idx.Order[0]); got != 2 {
		t.Fatalf("shard multiplier = %v, want 2", got)
	}
}

func TestIndexedShardScoreAcrossRefresh(t *testing.T) {
	idx := model.NewIndex("scored")
	idx.Settings["index.number_of_shards"] = 2
	idx.Mappings["properties"] = map[string]any{"title": map[string]any{"type": "text"}}
	idx.DocValues = make(map[string]model.DocFieldValues)
	for i, title := range []string{"red blue", "green", "yellow"} {
		id := strconv.Itoa(i)
		idx.Order = append(idx.Order, id)
		idx.Docs[id] = map[string]any{"title": title}
		idx.DocValues[id] = model.DocFieldValuesFromMap(map[string][]any{"title": {title}})
		idx.Routing[id] = "same-shard"
	}
	idx.Refresh()
	query := map[string]any{"match_phrase": map[string]any{"title": "red blue"}}
	check := func(want float64) {
		t.Helper()
		for _, dfs := range []bool{false, true} {
			if got := prepareShardScore(idx, query, dfs)("0"); got != want {
				t.Fatalf("dfs=%t: shard multiplier = %v, want %v", dfs, got, want)
			}
		}
	}
	check(3)
	before := slices.Clone(idx.SearchShardCounts())
	idx.NoteWrite("2")
	delete(idx.Docs, "2")
	delete(idx.DocValues, "2")
	delete(idx.Routing, "2")
	idx.NextSeq++
	view := idx.EnterSearchView()
	check(3)
	view.Leave()
	idx.Refresh()
	check(2)
	if slices.Equal(idx.SearchShardCounts(), before) {
		t.Fatal("refresh kept stale shard counts")
	}
}
