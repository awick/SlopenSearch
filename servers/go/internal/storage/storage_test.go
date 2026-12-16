package storage

import (
	"errors"
	"os"
	"path/filepath"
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

	if err := p.Persist(); err != nil {
		t.Fatalf("Persist: %v", err)
	}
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
	if err := p.Persist(); err != nil {
		t.Fatalf("Persist: %v", err)
	}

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
	if err := p.Persist(); err != nil {
		t.Fatalf("Persist: %v", err)
	}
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

func newWALTestStore(t *testing.T) *Store {
	t.Helper()
	t.Setenv("SLOP_TRANSLOG_DURABILITY", "request")
	dir := t.TempDir()
	journal, err := os.Create(filepath.Join(dir, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { journal.Close() })
	st := model.NewState()
	st.Indices["logs"] = model.NewIndex("logs")
	return &Store{
		dir: dir, st: &st, journal: journal, indices: make(map[string]*idxPersistState),
		locks: Locks{State: &sync.RWMutex{}, Ingest: &sync.RWMutex{}, Scripts: &sync.RWMutex{}},
	}
}

func TestPersistSyncsChangesAlreadyAppendedByAnotherRequest(t *testing.T) {
	p := newWALTestStore(t)
	target, err := p.appendChanges()
	if err != nil || target == 0 || p.synced.Load() >= target {
		t.Fatalf("expected an appended, unsynced request frame, target=%d, synced=%d, error=%v", target, p.synced.Load(), err)
	}
	if err := p.Persist(); err != nil {
		t.Fatal(err)
	}
	if p.synced.Load() < target || p.written.Load() != target {
		t.Fatalf("Persist should sync the existing frame, synced=%d, written=%d, target=%d", p.synced.Load(), p.written.Load(), target)
	}
}

func TestJournalAppendFailureDisablesFurtherWrites(t *testing.T) {
	p := newWALTestStore(t)
	if err := p.journal.Close(); err != nil {
		t.Fatal(err)
	}
	first := p.Persist()
	if !errors.Is(first, os.ErrClosed) {
		t.Fatalf("Persist should return the write failure, got %v", first)
	}
	if p.Failure() != first || p.Persist() != first || p.Flush() != first {
		t.Fatal("persistence must stay disabled after a failed append")
	}
}

func TestJournalSyncFailureDisablesFurtherWrites(t *testing.T) {
	p := newWALTestStore(t)
	target, err := p.appendChanges()
	if err != nil || target == 0 {
		t.Fatalf("expected an appended request frame, target=%d, error=%v", target, err)
	}
	if err := p.journal.Close(); err != nil {
		t.Fatal(err)
	}
	first := p.Persist()
	if first == nil || p.synced.Load() >= target {
		t.Fatalf("failed sync must leave the frame unconfirmed, synced=%d, target=%d, error=%v", p.synced.Load(), target, first)
	}
	if p.Failure() != first || p.Persist() != first || p.Flush() != first {
		t.Fatal("persistence must stay disabled after a failed sync")
	}
}
