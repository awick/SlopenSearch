package model

import (
	"reflect"
	"strconv"
	"testing"
)

func TestPostingsApplyTrackedChangesAfterRefresh(t *testing.T) {
	idx := NewIndex("terms")
	idx.DocValues = make(map[string]DocFieldValues)
	for i := range 128 {
		id := strconv.Itoa(i)
		idx.AppendOrder(id)
		idx.Docs[id] = map[string]any{}
		idx.DocValues[id] = DocFieldValuesFromMap(map[string][]any{"tag": {"live"}})
	}
	visits := 0
	lookup := func() map[string][]int32 {
		return idx.FieldPostings("tag", "keyword", func(values []any, add func(string)) bool {
			visits++
			for _, v := range values {
				add(v.(string))
			}
			return true
		})
	}
	if got := len(lookup()["live"]); got != 128 {
		t.Fatalf("initial live count = %d", got)
	}
	idx.NoteWrite("1")
	idx.TrackPostingWrite("1")
	idx.DocValues["1"] = DocFieldValuesFromMap(map[string][]any{"tag": {"updated"}})
	idx.MarkPending("1", idx.Docs["1"], true)
	idx.NoteWrite("2")
	idx.TrackPostingWrite("2")
	delete(idx.Docs, "2")
	delete(idx.DocValues, "2")
	idx.TrackPostingWrite("added")
	idx.AppendOrder("added")
	idx.Docs["added"] = map[string]any{}
	idx.DocValues["added"] = DocFieldValuesFromMap(map[string][]any{"tag": {"updated", "updated"}})
	idx.MarkPending("added", idx.Docs["added"], false)
	idx.DVGen += 3

	view := idx.EnterSearchView()
	if got := len(lookup()["live"]); got != 128 {
		t.Fatalf("unrefreshed live count = %d", got)
	}
	view.Leave()
	idx.Refresh()
	visits = 0
	postings := lookup()
	if got := len(postings["live"]); got != 126 {
		t.Fatalf("refreshed live count = %d", got)
	}
	if want := []int32{1, 128}; !reflect.DeepEqual(postings["updated"], want) {
		t.Fatalf("updated postings = %v, want %v", postings["updated"], want)
	}
	if visits > 5 {
		t.Fatalf("visited %d document values, expected only changed rows", visits)
	}
}
