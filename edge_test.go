package cow

import (
	"errors"
	"testing"
)

// A leaf snapshot (no children beyond the volume head) must delete cleanly.
func TestDeleteLeafSnapshot(t *testing.T) {
	s, fsys := newTestStore(t)
	defer s.Close()
	_ = s.CreateVolume("v", 4)
	_ = s.Write("v", 0, []byte("a"))
	before := s.PhysicalBlocksUsed()
	_ = s.Snapshot("v", "leaf")
	if err := s.DeleteSnapshot("leaf"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.snapshots["leaf"]; ok {
		t.Fatal("leaf snapshot still registered")
	}
	if s.PhysicalBlocksUsed() != before {
		t.Fatalf("used=%d want %d", s.PhysicalBlocksUsed(), before)
	}
	// Reopen stays consistent.
	_ = s.Close()
	s2, err := Open(fsys)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if _, ok := s2.snapshots["leaf"]; ok {
		t.Fatal("leaf snapshot resurfaced after reopen")
	}
}

// Discarding a block the head only inherits must insert a masking hole
// without releasing the ancestor's physical block, and survive reopen.
func TestDiscardInheritedBlock(t *testing.T) {
	s, _ := newTestStore(t)
	defer s.Close()
	_ = s.CreateVolume("v", 4)
	_ = s.Write("v", 0, []byte("a"))
	_ = s.Snapshot("v", "s")
	usedAfterSnap := s.PhysicalBlocksUsed()
	// Head has no own lbn0 entry; discard must still mask the snapshot's.
	if err := s.Discard("v", 0); err != nil {
		t.Fatal(err)
	}
	expectZero(t, s, "v", 0)
	// The snapshot's block is untouched.
	expectPBN(t, s, "s", 0, 0)
	if s.PhysicalBlocksUsed() != usedAfterSnap {
		t.Fatalf("discarding inherited block changed occupancy")
	}
	// Writing the block again after discard allocates a fresh pbn.
	_ = s.Write("v", 0, []byte("b"))
	if p, _ := s.resolvedPBN("v", 0); p != 1 {
		t.Fatalf("after discard+write pbn=%d want 1", p)
	}
}

func TestDiscardInheritedReopen(t *testing.T) {
	s, fsys := newTestStore(t)
	defer s.Close()
	_ = s.CreateVolume("v", 4)
	_ = s.Write("v", 0, []byte("a"))
	_ = s.Snapshot("v", "s")
	_ = s.Discard("v", 0)
	_ = s.Write("v", 0, []byte("b"))
	_ = s.Close()
	s2, err := Open(fsys)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	expectPBN(t, s2, "s", 0, 0)
	expectPBN(t, s2, "v", 0, 1)
}

// Deleting a cloned volume releases only its head; the parent snapshot
// and its other clones keep working.
func TestDeleteCloneKeepsParent(t *testing.T) {
	s, _ := newTestStore(t)
	defer s.Close()
	_ = s.CreateVolume("v", 4)
	_ = s.Write("v", 0, []byte("a"))
	_ = s.Snapshot("v", "s")
	_ = s.Clone("s", "c1")
	_ = s.Clone("s", "c2")
	_ = s.Write("c1", 1, []byte("x"))
	usedBefore := s.PhysicalBlocksUsed()
	if err := s.DeleteVolume("c1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.volumes["c1"]; ok {
		t.Fatal("c1 still present")
	}
	if _, ok := s.volumes["c2"]; !ok {
		t.Fatal("c2 wrongly removed")
	}
	if _, ok := s.snapshots["s"]; !ok {
		t.Fatal("parent snapshot wrongly removed")
	}
	// c1's exclusive block for lbn1 is freed; everything else remains.
	if s.PhysicalBlocksUsed() != usedBefore-1 {
		t.Fatalf("used=%d want %d", s.PhysicalBlocksUsed(), usedBefore-1)
	}
	expectPBN(t, s, "c2", 0, 0)
}

// Smallest-free-number allocation must reuse released blocks before
// touching higher numbers.
func TestAllocationReusesLowestFree(t *testing.T) {
	s, _ := newTestStore(t)
	defer s.Close()
	_ = s.CreateVolume("v", 4)
	_ = s.Write("v", 0, []byte("a")) // pbn0
	_ = s.Write("v", 1, []byte("b")) // pbn1
	_ = s.Write("v", 2, []byte("c")) // pbn2
	_ = s.Discard("v", 1)            // free pbn1
	_ = s.Write("v", 3, []byte("d")) // must take pbn1, not pbn3
	expectPBN(t, s, "v", 3, 1)
}

// Snapshot name colliding with a volume name and vice versa.
func TestNameCollisions(t *testing.T) {
	s, _ := newTestStore(t)
	defer s.Close()
	_ = s.CreateVolume("v", 2)
	_ = s.Snapshot("v", "snap")
	// Cloning into an existing volume name must report ErrExists, not
	// succeed silently.
	if !errors.Is(s.Clone("snap", "v"), ErrExists) {
		t.Fatal("clone into existing volume name must be ErrExists")
	}
	if !errors.Is(s.CreateVolume("snap", 2), ErrExists) {
		t.Fatal("volume named like a snapshot must be ErrExists")
	}
}

// Read on an orphan snapshot after its volume is deleted still works.
func TestOrphanSnapshotReadAndReopen(t *testing.T) {
	s, fsys := newTestStore(t)
	defer s.Close()
	_ = s.CreateVolume("v", 4)
	_ = s.Write("v", 0, []byte("a"))
	_ = s.Write("v", 1, []byte("b"))
	_ = s.Snapshot("v", "keep")
	_ = s.DeleteVolume("v")
	expectPBN(t, s, "keep", 0, 0)
	expectPBN(t, s, "keep", 1, 1)
	_ = s.Close()
	s2, err := Open(fsys)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	expectPBN(t, s2, "keep", 0, 0)
	expectPBN(t, s2, "keep", 1, 1)
	if err := s2.Clone("keep", "revived"); err != nil {
		t.Fatal(err)
	}
}
