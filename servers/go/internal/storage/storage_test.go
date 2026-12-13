package storage

import (
	"sync"
	"testing"

	"slopensearch/internal/model"
)

func TestIndexAsyncDurability(t *testing.T) {
	idx := model.NewIndex("logs")
	if indexAsyncDurability(idx) {
		t.Fatal("default index should not be async durability")
	}
	idx.Settings["index.translog.durability"] = "REQUEST"
	if indexAsyncDurability(idx) {
		t.Fatal("REQUEST should not be async durability")
	}
	idx.Settings["index.translog.durability"] = "async"
	if !indexAsyncDurability(idx) {
		t.Fatal("async should enable async durability")
	}
	idx.Settings["index.translog.durability"] = "ASYNC"
	if !indexAsyncDurability(idx) {
		t.Fatal("ASYNC (uppercase) should enable async durability")
	}
}

func TestPersistAsyncAndFlush(t *testing.T) {
	dir := t.TempDir()
	st := model.NewState()
	locks := Locks{
		State:   &sync.RWMutex{},
		Ingest:  &sync.RWMutex{},
		Scripts: &sync.RWMutex{},
	}
	p, err := Open(dir, &st, locks, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	locks.State.Lock()
	idx := model.NewIndex("async-idx")
	idx.Settings["index.translog.durability"] = "async"
	idx.Docs["1"] = map[string]any{"msg": "hello"}
	idx.Order = []string{"1"}
	st.Indices["async-idx"] = idx
	locks.State.Unlock()

	p.Persist()
	if err := p.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if p.synced.Load() < p.written.Load() {
		t.Fatalf("expected synced >= written after Flush: synced=%d written=%d", p.synced.Load(), p.written.Load())
	}
}

func TestIncrementalWALRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st := model.NewState()
	locks := Locks{
		State:   &sync.RWMutex{},
		Ingest:  &sync.RWMutex{},
		Scripts: &sync.RWMutex{},
	}
	p, err := Open(dir, &st, locks, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	locks.State.Lock()
	idx := model.NewIndex("wal-idx")
	for i := 0; i < 50; i++ {
		id := string(rune('a'+i/26)) + string(rune('a'+i%26))
		idx.Docs[id] = map[string]any{"n": float64(i)}
		idx.Versions[id] = 1
		idx.SeqNos[id] = idx.AllocSeqNo()
		idx.PrimaryTerms[id] = 1
		idx.AppendOrder(id)
		idx.MarkWalDoc(id)
	}
	st.Indices["wal-idx"] = idx
	locks.State.Unlock()
	p.Persist()

	// Now perform one incremental update and one incremental delete.
	locks.State.Lock()
	idx.Docs["aa"] = map[string]any{"n": float64(999)}
	idx.Versions["aa"] = 2
	idx.SeqNos["aa"] = idx.AllocSeqNo()
	idx.MarkWalDoc("aa")

	delete(idx.Docs, "ab")
	idx.Versions["ab"] = 2
	idx.SeqNos["ab"] = idx.AllocSeqNo()
	idx.MarkWalDoc("ab")
	locks.State.Unlock()
	p.Persist()
	p.lock.Close()

	// Recover into a fresh state and verify.
	st2 := model.NewState()
	locks2 := Locks{
		State:   &sync.RWMutex{},
		Ingest:  &sync.RWMutex{},
		Scripts: &sync.RWMutex{},
	}
	p2, err := Open(dir, &st2, locks2, func(*model.Index) {})
	if err != nil {
		t.Fatalf("Re-Open: %v", err)
	}
	defer p2.lock.Close()
	got := st2.Indices["wal-idx"]
	if got == nil {
		t.Fatal("recovered index missing")
	}
	if len(got.Docs) != 49 {
		t.Fatalf("expected 49 docs, got %d", len(got.Docs))
	}
	if got.Docs["aa"]["n"] != float64(999) {
		t.Fatalf("expected updated doc aa=999, got %v", got.Docs["aa"])
	}
	if _, exists := got.Docs["ab"]; exists {
		t.Fatal("expected deleted doc ab to stay deleted after recovery")
	}
}
