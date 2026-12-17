package search

import "sort"

// CanCollectTopScores recognizes leaf queries whose evaluator either produces
// ordered scores or reports an error. Other queries keep the full stable sort.
func CanCollectTopScores(query map[string]any) bool {
	if len(query) != 1 {
		return false
	}
	for kind, raw := range query {
		body, ok := raw.(map[string]any)
		if !ok || body == nil {
			return false
		}
		if _, hasBoost := body["boost"]; hasBoost {
			return false
		}
		switch kind {
		case "term", "match_phrase":
			if len(body) != 1 {
				return false
			}
			_, value, _ := singleEntry(body)
			_, scalar := value.(string)
			return scalar
		case "match":
			if len(body) != 1 {
				return false
			}
			_, value, _ := singleEntry(body)
			switch value.(type) {
			case string, map[string]any:
				return true
			}
			return false
		case "terms", "function_score", "bool", "range", "geo_distance", "geo_bounding_box",
			"constant_score", "multi_match", "dis_max":
			return true
		case "script_score":
			script, _ := body["script"].(map[string]any)
			return body["script"] != nil && script["lang"] != "knn"
		}
	}
	return false
}

// TopScores collects a stable prefix in descending score order and counts
// all matches, including any that sort behind the requested result window.
type TopScores struct {
	limit int
	total int
	hits  scoreHeap
}

func NewTopScores(limit int) *TopScores {
	return &TopScores{limit: limit, hits: make(scoreHeap, 0, limit)}
}

func (t *TopScores) Add(hit MultiHit) {
	entry := rankedHit{hit, t.total}
	t.total++
	if len(t.hits) < t.limit {
		t.hits = append(t.hits, entry)
		if len(t.hits) == t.limit {
			t.initHeap()
		}
	} else if hit.Score > t.hits[0].hit.Score {
		// A tie loses to the document collected earlier.
		t.hits[0] = entry
		t.siftDown(0)
	}
}

func (t *TopScores) initHeap() {
	for i := len(t.hits)/2 - 1; i >= 0; i-- {
		t.siftDown(i)
	}
}

func (t *TopScores) siftDown(i int) {
	h := t.hits
	n := len(h)
	e := h[i]
	for {
		j1 := 2*i + 1
		if j1 >= n {
			break
		}
		j := j1
		if j2 := j1 + 1; j2 < n {
			if h[j2].hit.Score < h[j1].hit.Score ||
				(h[j2].hit.Score == h[j1].hit.Score && h[j2].position > h[j1].position) {
				j = j2
			}
		}
		if e.hit.Score < h[j].hit.Score ||
			(e.hit.Score == h[j].hit.Score && e.position > h[j].position) {
			break
		}
		h[i] = h[j]
		i = j
	}
	h[i] = e
}

// Accepts reports whether a document with the given score can enter the top-K heap.
func (t *TopScores) Accepts(score float64) bool {
	return len(t.hits) < t.limit || score > t.hits[0].hit.Score
}

// Skip records n matched documents whose score cannot enter the top-K heap.
func (t *TopScores) Skip(n int) {
	t.total += n
}

func (t *TopScores) Results() ([]MultiHit, int) {
	sort.Sort(sort.Reverse(t.hits))
	hits := make([]MultiHit, len(t.hits))
	for i, entry := range t.hits {
		hits[i] = entry.hit
	}
	return hits, t.total
}

type rankedHit struct {
	hit      MultiHit
	position int
}

type scoreHeap []rankedHit

func (h scoreHeap) Len() int      { return len(h) }
func (h scoreHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h scoreHeap) Less(i, j int) bool {
	if h[i].hit.Score == h[j].hit.Score {
		return h[i].position > h[j].position
	}
	return h[i].hit.Score < h[j].hit.Score
}

func (*scoreHeap) Push(any) { panic("score heap has fixed size") }
func (*scoreHeap) Pop() any { panic("score heap has fixed size") }
