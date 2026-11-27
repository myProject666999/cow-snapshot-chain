package cow

import (
	"fmt"
	"sync"
	"testing"
)

// TestConcurrentAccess hammers one store from many goroutines while the
// race detector watches. After the workload, every reference count must
// equal the number of layer mappings referencing that physical block.
func TestConcurrentAccess(t *testing.T) {
	fsys := NewMemFS()
	s, err := Open(fsys)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateVolume("v", 16); err != nil {
		t.Fatal(err)
	}

	const goroutines = 8
	const iterations = 50
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				lbn := uint64((g + i) % 16)
				if err := s.Write("v", lbn, []byte(fmt.Sprintf("g%d-i%d", g, i))); err != nil {
					t.Errorf("write: %v", err)
					return
				}
				if _, err := s.Read("v", lbn); err != nil {
					t.Errorf("read: %v", err)
					return
				}
				if i%5 == 0 {
					if err := s.Discard("v", lbn); err != nil {
						t.Errorf("discard: %v", err)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()

	// Cross-check refcounts against the actual mapping graph.
	counts := map[uint64]int{}
	for _, l := range s.layers {
		for _, pbn := range l.entries {
			if pbn != holePBN {
				counts[pbn]++
			}
		}
	}
	for pbn, want := range counts {
		if got := s.refs[pbn]; got != want {
			t.Fatalf("pbn %d refs=%d want %d", pbn, got, want)
		}
	}
}
