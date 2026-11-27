package cow

import "testing"

// This file quantifies the trade-off the specification asks for: when a
// snapshot with multiple children is deleted, its entries can be merged
// either by SHARING every physical block among the children (the design
// this library implements, raising one reference count per merged entry)
// or by COPYING the block once per child (allocating a fresh physical
// block and copying the bytes for every child).
//
// copyMergeOccupancy models the copy alternative without touching the
// real store, so the two policies can be compared on one concrete input.

// copyMergeOccupancy simulates the "replicate per child" policy on the
// same merge the store performs via sharing. It returns the number of
// physical blocks that policy would occupy after the merge, given:
//   - sharedEntries: non-hole entries merged into every child (lbn count),
//   - childCount:    how many child layers receive them,
//   - freeBefore:    physical blocks already free and reusable,
//   - otherBlocks:   physical blocks occupied by unrelated mappings.
func copyMergeOccupancy(sharedEntries, childCount, freeBefore, otherBlocks int) (occupied, newlyAllocated int) {
	need := sharedEntries * childCount
	allocated := need - freeBefore
	if allocated < 0 {
		allocated = 0
	}
	occupied = otherBlocks + need
	return occupied, allocated
}

// TestSharedVsCopyConcreteInput is the concrete input requested by the
// specification, built through the real API:
//
//	volume v, 4 blocks; write blocks 0,1,2; snapshot s;
//	clone s twice -> children c1, c2 (plus v's new head, three children);
//	delete s while every child still resolves blocks 0,1,2 through it.
//
// Under sharing, the three blocks keep their physical numbers 0,1,2 and
// merely gain references. Under copying, each of the three children would
// need its own private copy of the three blocks.
func TestSharedVsCopyConcreteInput(t *testing.T) {
	fsys := NewMemFS()
	s, err := Open(fsys)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const nblocks = 4
	if err := s.CreateVolume("v", nblocks); err != nil {
		t.Fatal(err)
	}
	for i := uint64(0); i < 3; i++ {
		if err := s.Write("v", i, []byte{byte('a' + i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Snapshot("v", "s"); err != nil {
		t.Fatal(err)
	}
	// Three direct children of s: v's new head plus two clones.
	if err := s.Clone("s", "c1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Clone("s", "c2"); err != nil {
		t.Fatal(err)
	}

	sharedEntries := 3 // lbn 0,1,2 reachable only through s
	childCount := 3    // v head, c1, c2
	usedBeforeDelete := s.PhysicalBlocksUsed()
	if usedBeforeDelete != 3 {
		t.Fatalf("setup: used=%d want 3", usedBeforeDelete)
	}

	// Sharing policy (the actual implementation): delete s.
	if err := s.DeleteSnapshot("s"); err != nil {
		t.Fatal(err)
	}
	sharedOccupied := s.PhysicalBlocksUsed()
	if sharedOccupied != 3 {
		t.Fatalf("sharing: occupied=%d want 3 (blocks 0,1,2 retained)", sharedOccupied)
	}
	// Every retained block is now referenced by all three children.
	for pbn := uint64(0); pbn < 3; pbn++ {
		if got := s.refs[pbn]; got != childCount {
			t.Fatalf("sharing: pbn%d refs=%d want %d", pbn, got, childCount)
		}
	}
	// Every child still resolves every block to the same physical number.
	for _, child := range []string{"v", "c1", "c2"} {
		for lbn := uint64(0); lbn < 3; lbn++ {
			p, err := s.resolvedPBN(child, lbn)
			if err != nil {
				t.Fatal(err)
			}
			if p != lbn {
				t.Fatalf("sharing: %s lbn%d -> pbn%d, want shared pbn%d", child, lbn, p, lbn)
			}
		}
	}

	// Copy policy on the identical input. Before the merge no block is
	// free (0,1,2 all held by s), and there are no other occupied blocks.
	copyOccupied, allocated := copyMergeOccupancy(sharedEntries, childCount, 0, 0)
	if copyOccupied != 9 {
		t.Fatalf("copy: occupied=%d want 9", copyOccupied)
	}
	if allocated != 9 {
		t.Fatalf("copy: newly allocated=%d want 9", allocated)
	}

	// Report the write-amplification and occupancy gap explicitly.
	t.Logf("concrete input: %d entries x %d children", sharedEntries, childCount)
	t.Logf("sharing policy: %d physical blocks, 0 bytes copied on merge", sharedOccupied)
	t.Logf("copy policy:    %d physical blocks, %d block copies on merge",
		copyOccupied, sharedEntries*childCount)
	if copyOccupied <= sharedOccupied {
		t.Fatal("copy policy cannot use fewer blocks than sharing")
	}
}

// TestSharedVsCopyWithFreedBlocks shows the copy alternative can reuse
// physical blocks freed earlier in the sequence, narrowing — but never
// closing — the gap, while still paying the byte-copy write amplification.
func TestSharedVsCopyWithFreedBlocks(t *testing.T) {
	// Same shape: 2 shared entries, 2 children, but 1 block already free.
	occupied, allocated := copyMergeOccupancy(2, 2, 1, 5)
	if occupied != 9 { // 5 unrelated + 4 copies
		t.Fatalf("occupied=%d want 9", occupied)
	}
	if allocated != 3 { // need 4, one reusable free block
		t.Fatalf("allocated=%d want 3", allocated)
	}
	// Sharing would add zero blocks: entries just gain references on top
	// of the 5 already occupied, i.e. 5 total versus 9 under copying.
	if !(5 < occupied) {
		t.Fatal("expected sharing to occupy fewer blocks")
	}
}
