package httpapi

import (
	"strconv"
	"testing"

	"slopensearch/internal/model"
)

func TestShardScoreForExistingRoutingConfiguration(t *testing.T) {
	idx := &model.Index{
		Settings: map[string]any{"number_of_shards": 2, "number_of_routing_shards": 3},
		Docs:     map[string]map[string]any{}, DocValues: map[string]map[string][]any{},
	}
	for n := range 100 {
		id := strconv.Itoa(n)
		if idx.DocShard(id) != 2 {
			continue
		}
		idx.Order = append(idx.Order, id)
		idx.Docs[id] = map[string]any{}
		if len(idx.Order) == 1 {
			idx.DocValues[id] = map[string][]any{"tag": {"red"}}
		} else {
			idx.DocValues[id] = map[string][]any{"tag": {"blue"}}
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
