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
