package cow

import (
	"errors"
	"testing"
)

// buildCrashTree creates: s1 (root) with two child branches — s2 leads to
// volume v's head, and clone w's head is a second direct child of s1.
// Deleting s1 therefore merges into two child layers, exercising the
// "after first child, before second child" crash point.
func buildCrashTree(t *testing.T, fsys *MemFS, hook CrashHook) *Store {
	t.Helper()
	s, err := Open(fsys, WithCrashHook(hook))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := s.CreateVolume("v", 6); err != nil {
		t.Fatal(err)
	}
	_ = s.Write("v", 0, []byte("a"))
	_ = s.Write("v", 1, []byte("b"))
	_ = s.Write("v", 2, []byte("c"))
	if err := s.Snapshot("v", "s1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Clone("s1", "w"); err != nil {
		t.Fatal(err)
	}
	// Diverge both branches so each head has its own mapping too.
	_ = s.Write("v", 3, []byte("d")) // v head: lbn3
	_ = s.Write("w", 4, []byte("e")) // w head: lbn4
	if err := s.Snapshot("v", "s2"); err != nil {
		t.Fatal(err)
	}
	return s
}

// crashOnce returns a hook that fires exactly once, at point, for the
// named snapshot.
func crashOnce(point CrashPoint, snap string) (*bool, CrashHook) {
	fired := false
	ptr := &fired
	return ptr, func(p CrashPoint, name string) bool {
		if !*ptr && p == point && name == snap {
			*ptr = true
			return true
		}
		return false
	}
}

// verifyPostDeleteInvariants checks the state every successful or
// recovered s1 deletion must end in. Block contents are memory-only, so
// after a reopen these assertions use physical-block mappings, not bytes.
func verifyPostDeleteInvariants(t *testing.T, s *Store, usedBefore int) {
	t.Helper()
	// s1 is gone.
	if _, ok := s.snapshots["s1"]; ok {
		t.Fatal("s1 still present after delete/recovery")
	}
	if _, ok := s.layers["v#h1"]; ok {
		t.Fatal("frozen layer v#h1 still present")
	}
	// Both surviving branches resolve s1's blocks to the same physical
	// blocks s1 held (pbn 0, 1, 2), proving the merge reached every child.
	for _, lbn := range []uint64{0, 1, 2} {
		pa, err := s.resolvedPBN("s2", lbn)
		if err != nil {
			t.Fatal(err)
		}
		pb, err := s.resolvedPBN("w", lbn)
		if err != nil {
			t.Fatal(err)
		}
		if pa != lbn || pb != lbn {
			t.Fatalf("lbn %d: s2->pbn%d w->pbn%d, want pbn%d on both", lbn, pa, pb, lbn)
		}
	}
	// Refcounts are exactly the number of layer mappings per pbn.
	counts := map[uint64]int{}
	for _, l := range s.layers {
		for _, pbn := range l.entries {
			if pbn != holePBN {
				counts[pbn]++
			}
		}
	}
	for pbn, want := range counts {
		got := s.refs[pbn]
		if got != want {
			t.Fatalf("pbn %d refs=%d want %d\n%s", pbn, got, want, s.DebugString())
		}
		if got <= 0 {
			t.Fatalf("pbn %d non-positive refcount", pbn)
		}
	}
	if used := s.PhysicalBlocksUsed(); used > usedBefore {
		t.Fatalf("physical block leak: %d > %d", used, usedBefore)
	}
	// No negative refcounts anywhere.
	for pbn, c := range s.refs {
		if c < 0 {
			t.Fatalf("negative refcount on pbn %d", pbn)
		}
	}
}

func TestCrashAfterIntent(t *testing.T) {
	fsys := NewMemFS()
	_, hook := crashOnce(CrashAfterIntent, "s1")
	s := buildCrashTree(t, fsys, hook)
	usedBefore := s.PhysicalBlocksUsed()

	err := s.DeleteSnapshot("s1")
	if !errors.Is(err, ErrInjectedCrash) {
		t.Fatalf("want injected crash, got %v", err)
	}

	// Reopen: the intent must be redone to completion.
	s2, err := Open(fsys)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if s2.Stats().RedoPlans != 1 {
		t.Fatalf("RedoPlans=%d want 1", s2.Stats().RedoPlans)
	}
	verifyPostDeleteInvariants(t, s2, usedBefore)

	// A second reopen finds a completion record and must redo nothing.
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}
	s3, err := Open(fsys)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if s3.Stats().RedoPlans != 0 {
		t.Fatalf("second reopen RedoPlans=%d want 0", s3.Stats().RedoPlans)
	}
	verifyPostDeleteInvariants(t, s3, usedBefore)
}

func TestCrashAfterFirstChild(t *testing.T) {
	fsys := NewMemFS()
	_, hook := crashOnce(CrashAfterFirstChild, "s1")
	s := buildCrashTree(t, fsys, hook)
	usedBefore := s.PhysicalBlocksUsed()

	err := s.DeleteSnapshot("s1")
	if !errors.Is(err, ErrInjectedCrash) {
		t.Fatalf("want injected crash, got %v", err)
	}

	// Reopen must finish the second child without double-counting the
	// entries already merged into the first child.
	s2, err := Open(fsys)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if s2.Stats().RedoPlans != 1 {
		t.Fatalf("RedoPlans=%d want 1", s2.Stats().RedoPlans)
	}
	verifyPostDeleteInvariants(t, s2, usedBefore)

	// The first child's merged entries must carry exactly one reference
	// each, not two. Count mappings directly.
	for _, lbn := range []uint64{0, 1, 2} {
		p, err := s2.resolvedPBN("s2", lbn)
		if err != nil {
			t.Fatal(err)
		}
		// Count how many surviving layer mappings reference that pbn.
		n := 0
		for _, l := range s2.layers {
			if v, ok := l.entries[lbn]; ok && v == p {
				n++
			}
		}
		if s2.refs[p] != n {
			t.Fatalf("lbn %d pbn %d refs=%d but %d mappings", lbn, p, s2.refs[p], n)
		}
	}
}

func TestCrashBeforeDone(t *testing.T) {
	fsys := NewMemFS()
	_, hook := crashOnce(CrashBeforeDone, "s1")
	s := buildCrashTree(t, fsys, hook)
	usedBefore := s.PhysicalBlocksUsed()

	err := s.DeleteSnapshot("s1")
	if !errors.Is(err, ErrInjectedCrash) {
		t.Fatalf("want injected crash, got %v", err)
	}

	// The merge already finished in memory but the completion record is
	// missing. Redo must detect the layer is gone and simply append done.
	s2, err := Open(fsys)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if s2.Stats().RedoPlans != 1 {
		t.Fatalf("RedoPlans=%d want 1", s2.Stats().RedoPlans)
	}
	// The durable log ends at the intent record; the in-memory merge that
	// had finished before the crash is gone with the process. Replay
	// rebuilds the deleted layer from earlier records and therefore merges
	// the entries again — which is correct and idempotent because the
	// rebuilt child layers start empty. What must never happen is a
	// reference count above the number of surviving mappings, checked by
	// verifyPostDeleteInvariants.
	if s2.Stats().RedoMergedEntries == 0 {
		t.Fatal("expected redo to merge entries into the rebuilt child layers")
	}
	verifyPostDeleteInvariants(t, s2, usedBefore)
}

// TestRedoIdempotentExplicitly re-runs mergePlan on an already-merged
// graph and asserts reference counts do not move.
func TestRedoIdempotentExplicitly(t *testing.T) {
	fsys := NewMemFS()
	s := buildCrashTree(t, fsys, nil)
	layerName := s.snapshots["s1"]
	L := s.layers[layerName]
	plan := s.buildDeletePlan(L)
	if err := s.lg.append(rec{typ: recDeleteIntent, plan: plan}); err != nil {
		t.Fatal(err)
	}
	if err := s.mergePlan(plan, "s1"); err != nil {
		t.Fatal(err)
	}
	snapshotRefs := map[uint64]int{}
	for k, v := range s.refs {
		snapshotRefs[k] = v
	}
	// Running it again is a no-op because the layer no longer exists.
	if err := s.mergePlan(plan, "s1"); err != nil {
		t.Fatalf("second mergePlan: %v", err)
	}
	for k, v := range snapshotRefs {
		if s.refs[k] != v {
			t.Fatalf("pbn %d refs changed %d -> %d on redo", k, v, s.refs[k])
		}
	}
}

// TestCrashWithThreeChildren stresses fan-out wider than two.
func TestCrashWithThreeChildren(t *testing.T) {
	fsys := NewMemFS()
	_, hook := crashOnce(CrashAfterFirstChild, "root")
	s, err := Open(fsys, WithCrashHook(hook))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_ = s.CreateVolume("v", 4)
	_ = s.Write("v", 0, []byte("x"))
	_ = s.Snapshot("v", "root")
	_ = s.Clone("root", "c1")
	_ = s.Clone("root", "c2")
	_ = s.Clone("root", "c3")
	usedBefore := s.PhysicalBlocksUsed()

	if err := s.DeleteSnapshot("root"); !errors.Is(err, ErrInjectedCrash) {
		t.Fatalf("want crash, got %v", err)
	}
	s2, err := Open(fsys)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	for _, name := range []string{"c1", "c2", "c3"} {
		p, err := s2.resolvedPBN(name, 0)
		if err != nil {
			t.Fatal(err)
		}
		if p != 0 {
			t.Fatalf("%s lbn0 -> pbn%d, want pbn0", name, p)
		}
	}
	// root has four direct child layers: v's new head plus c1, c2, c3.
	// pbn0 therefore ends referenced by exactly four mappings.
	if s2.refs[0] != 4 {
		t.Fatalf("pbn0 refs=%d want 4\n%s", s2.refs[0], s2.DebugString())
	}
	if s2.PhysicalBlocksUsed() != usedBefore {
		t.Fatalf("used=%d want %d", s2.PhysicalBlocksUsed(), usedBefore)
	}
}

// TestEventHookCounts verifies the counting hook observes merges and only
// carries names/block numbers.
func TestEventHookCounts(t *testing.T) {
	fsys := NewMemFS()
	var merges, redos int
	s, err := Open(fsys, WithEventHook(func(ev Event, layerName string, lbn, pbn uint64) {
		switch ev {
		case EventMergeEntry:
			merges++
		case EventRedo:
			redos++
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.CreateVolume("v", 2)
	_ = s.Write("v", 0, []byte("z"))
	_ = s.Snapshot("v", "s")
	_ = s.Clone("s", "w")
	if err := s.DeleteSnapshot("s"); err != nil {
		t.Fatal(err)
	}
	// s has two child layers (v's new head and w's head), neither mapping
	// lbn0, so the single entry merges into both: two merge events.
	if merges != 2 {
		t.Fatalf("merge events=%d want 2", merges)
	}
	if redos != 0 {
		t.Fatalf("redo events=%d want 0", redos)
	}
	// And the shared physical block ends with exactly two references.
	if s.refs[0] != 2 {
		t.Fatalf("pbn0 refs=%d want 2", s.refs[0])
	}
}
