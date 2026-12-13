package httpapi

import (
	"sync"
	"testing"
)

func TestRandomUUIDConcurrent(t *testing.T) {
	const workers = 8
	const perWorker = 200
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				id := randomUUID()
				if len(id) != 22 {
					t.Errorf("unexpected uuid length %d: %q", len(id), id)
				}
			}
		}()
	}
	wg.Wait()
}
