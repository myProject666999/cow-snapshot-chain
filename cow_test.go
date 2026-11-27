package cow

import (
	"bytes"
	"errors"
	"testing"
)

func newTestStore(t *testing.T) (*Store, *MemFS) {
	t.Helper()
	fsys := NewMemFS()
	s, err := Open(fsys)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s, fsys
}

func expectZero(t *testing.T, s *Store, name string, lbn uint64) {
	t.Helper()
	got, err := s.Read(name, lbn)
	if err != nil {
		t.Fatalf("Read(%s,%d): %v", name, lbn, err)
	}
	if len(got) != 0 {
		t.Fatalf("Read(%s,%d) = %q, want zero block", name, lbn, got)
	}
}

func expectData(t *testing.T, s *Store, name string, lbn uint64, want []byte) {
	t.Helper()
	got, err := s.Read(name, lbn)
	if err != nil {
		t.Fatalf("Read(%s,%d): %v", name, lbn, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Read(%s,%d) = %q, want %q", name, lbn, got, want)
	}
}

func expectDiff(t *testing.T, s *Store, a, b string, want []uint64) {
	t.Helper()
	got, err := s.Diff(a, b)
	if err != nil {
		t.Fatalf("Diff(%s,%s): %v", a, b, err)
	}
	if !u64Equal(got, want) {
		t.Fatalf("Diff(%s,%s) = %v, want %v", a, b, got, want)
	}
}

func u64Equal(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func expectUsed(t *testing.T, s *Store, want int) {
	t.Helper()
	got := s.PhysicalBlocksUsed()
	if got != want {
		t.Fatalf("physical blocks used = %d, want %d\n%s", got, want, s.DebugString())
	}
}

// resolvedPBN walks the chain exactly like Read and returns the physical
// block behind lbn, or holePBN for a zero-resolution.
func (s *Store) resolvedPBN(startName string, lbn uint64) (uint64, error) {
	start, err := s.resolveStart(startName)
	if err != nil {
		return 0, err
	}
	for l := start; l != nil; l = s.layers[l.parent] {
		if pbn, ok := l.entries[lbn]; ok {
			return pbn, nil
		}
		if l.parent == "" {
			break
		}
	}
	return holePBN, nil
}

func expectPBN(t *testing.T, s *Store, name string, lbn, want uint64) {
	t.Helper()
	got, err := s.resolvedPBN(name, lbn)
	if err != nil {
		t.Fatalf("resolve %s/%d: %v", name, lbn, err)
	}
	if got != want {
		t.Fatalf("%s lbn %d -> pbn %d, want %d", name, lbn, got, want)
	}
}

// TestScriptedSequence reproduces the exact worked example from the
// specification, block for block.
func TestScriptedSequence(t *testing.T) {
	s, _ := newTestStore(t)
	defer s.Close()

	if err := s.CreateVolume("v", 8); err != nil {
		t.Fatal(err)
	}
	mustWrite := func(vol string, lbn uint64, data string) {
		t.Helper()
		if err := s.Write(vol, lbn, []byte(data)); err != nil {
			t.Fatalf("Write %s/%d: %v", vol, lbn, err)
		}
	}

	mustWrite("v", 0, "b0")
	mustWrite("v", 1, "b1")
	mustWrite("v", 2, "b2")
	expectUsed(t, s, 3)
	expectPBN(t, s, "v", 0, 0)
	expectPBN(t, s, "v", 1, 1)
	expectPBN(t, s, "v", 2, 2)

	if err := s.Snapshot("v", "s1"); err != nil {
		t.Fatal(err)
	}

	mustWrite("v", 1, "b1b") // new pbn 3; pbn1 held by s1
	expectPBN(t, s, "v", 1, 3)
	mustWrite("v", 3, "b3") // pbn 4
	expectPBN(t, s, "v", 3, 4)
	if err := s.Discard("v", 2); err != nil {
		t.Fatal(err)
	}
	expectZero(t, s, "v", 2)
	if err := s.Snapshot("v", "s2"); err != nil {
		t.Fatal(err)
	}

	mustWrite("v", 3, "b3b") // pbn 5; pbn4 held by s2
	expectPBN(t, s, "v", 3, 5)
	mustWrite("v", 5, "b5") // pbn 6
	expectPBN(t, s, "v", 5, 6)
	if err := s.Snapshot("v", "s3"); err != nil {
		t.Fatal(err)
	}

	if err := s.Clone("s2", "w"); err != nil {
		t.Fatal(err)
	}
	mustWrite("w", 4, "w4") // pbn 7
	mustWrite("w", 0, "w0") // pbn 8
	expectUsed(t, s, 9)

	expectDiff(t, s, "s1", "s2", []uint64{1, 2, 3})
	expectDiff(t, s, "s2", "s3", []uint64{3, 5})
	expectDiff(t, s, "s1", "s3", []uint64{1, 2, 3, 5})
	expectDiff(t, s, "s3", "w", []uint64{0, 3, 4, 5})

	// Delete s1: only s2 is its child; lbn0 (pbn0) merges down, pbn1/pbn2
	// are released.
	if err := s.DeleteSnapshot("s1"); err != nil {
		t.Fatal(err)
	}
	expectUsed(t, s, 7)
	expectPBN(t, s, "s2", 0, 0)
	expectZero(t, s, "s2", 2)
	// Freed smallest pbns get reused first.
	mustWrite("v", 6, "b6")
	expectPBN(t, s, "v", 6, 1)
	mustWrite("v", 7, "b7")
	expectPBN(t, s, "v", 7, 2)
	expectUsed(t, s, 9)
	expectDiff(t, s, "s2", "s3", []uint64{3, 5})
	expectDiff(t, s, "s3", "w", []uint64{0, 3, 4, 5})

	// Delete s2: two children s3-head and w-head; holes without a parent
	// are dropped; shared pbn3 takes a second reference.
	if err := s.DeleteSnapshot("s2"); err != nil {
		t.Fatal(err)
	}
	expectUsed(t, s, 9)
	if _, ok := s.snapshots["s2"]; ok {
		t.Fatal("s2 still registered")
	}
	// s3 resolves: lbn0->0, lbn1->3, lbn3->5, lbn5->6, rest zero.
	expectPBN(t, s, "s3", 0, 0)
	expectPBN(t, s, "s3", 1, 3)
	expectPBN(t, s, "s3", 3, 5)
	expectPBN(t, s, "s3", 5, 6)
	expectZero(t, s, "s3", 2)
	expectZero(t, s, "s3", 4)
	// w resolves: lbn0->8, lbn1->3, lbn3->4, lbn4->7, rest zero.
	expectPBN(t, s, "w", 0, 8)
	expectPBN(t, s, "w", 1, 3)
	expectPBN(t, s, "w", 3, 4)
	expectPBN(t, s, "w", 4, 7)
	expectZero(t, s, "w", 2)
	expectZero(t, s, "w", 5)
	// pbn3 is shared: refcount 2.
	if s.refs[3] != 2 {
		t.Fatalf("pbn3 refs = %d, want 2", s.refs[3])
	}

	// Delete volume w: releases 4, 7, 8 only.
	if err := s.DeleteVolume("w"); err != nil {
		t.Fatal(err)
	}
	expectUsed(t, s, 6)
	for _, p := range []uint64{4, 7, 8} {
		if _, used := s.refs[p]; used {
			t.Fatalf("pbn %d still referenced after deleting w", p)
		}
	}
	remaining := []uint64{0, 1, 2, 3, 5, 6}
	for _, p := range remaining {
		if s.refs[p] <= 0 {
			t.Fatalf("pbn %d missing, refs=%v", p, s.refs)
		}
	}

	// Delete volume v: s3 survives, holding 0, 3, 5, 6; head-only 1, 2 freed.
	if err := s.DeleteVolume("v"); err != nil {
		t.Fatal(err)
	}
	expectUsed(t, s, 4)
	for _, p := range []uint64{1, 2} {
		if _, used := s.refs[p]; used {
			t.Fatalf("pbn %d should have been freed with v's head", p)
		}
	}
	for _, p := range []uint64{0, 3, 5, 6} {
		if s.refs[p] <= 0 {
			t.Fatalf("snapshot s3 lost pbn %d", p)
		}
	}
	// The orphan snapshot remains readable and cloneable.
	expectData(t, s, "s3", 1, []byte("b1b"))
	expectData(t, s, "s3", 3, []byte("b3b"))
	expectZero(t, s, "s3", 2)
	if err := s.Clone("s3", "w2"); err != nil {
		t.Fatalf("clone orphan snapshot: %v", err)
	}
	expectData(t, s, "w2", 5, []byte("b5"))
}

// TestReverseDeletionOrder covers: deleting s2 before s1 must not let s3
// ever see s1's pbn2 through lbn2 — the hole has to keep masking it.
func TestReverseDeletionOrder(t *testing.T) {
	s, fsys := newTestStore(t)
	defer s.Close()

	if err := s.CreateVolume("v", 8); err != nil {
		t.Fatal(err)
	}
	_ = s.Write("v", 0, []byte("b0"))
	_ = s.Write("v", 1, []byte("b1"))
	_ = s.Write("v", 2, []byte("b2"))
	if err := s.Snapshot("v", "s1"); err != nil {
		t.Fatal(err)
	}
	_ = s.Write("v", 1, []byte("b1b"))
	_ = s.Write("v", 3, []byte("b3"))
	_ = s.Discard("v", 2)
	if err := s.Snapshot("v", "s2"); err != nil {
		t.Fatal(err)
	}
	_ = s.Write("v", 3, []byte("b3b"))
	_ = s.Write("v", 5, []byte("b5"))
	if err := s.Snapshot("v", "s3"); err != nil {
		t.Fatal(err)
	}
	before := s.PhysicalBlocksUsed()

	// Delete s2 first. Its hole at lbn2 MUST be merged into s3's head
	// because s2 still has parent s1 above it.
	if err := s.DeleteSnapshot("s2"); err != nil {
		t.Fatal(err)
	}
	expectZero(t, s, "s3", 2)
	// And after s1 goes, still zero — the merged hole masks s1's data.
	if err := s.DeleteSnapshot("s1"); err != nil {
		t.Fatal(err)
	}
	expectZero(t, s, "s3", 2)
	// After s1 removal the hole's purpose is gone, but the block must
	// remain all-zero regardless of whether the entry is retained.
	expectPBN(t, s, "s3", 2, holePBN)
	if s.PhysicalBlocksUsed() > before {
		t.Fatalf("physical blocks grew after deletions: %d > %d", s.PhysicalBlocksUsed(), before)
	}

	// Persistence check: reopen and re-verify.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(fsys)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	expectZero(t, s2, "s3", 2)
	expectPBN(t, s2, "s3", 1, 3)
}

func TestErrorsAndNoLogWrites(t *testing.T) {
	s, fsys := newTestStore(t)
	defer s.Close()

	if err := s.CreateVolume("v", 4); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.Snapshot("v", "v"), ErrExists) {
		t.Fatal("want ErrExists when snapshot name clashes with volume")
	}
	_ = s.Snapshot("v", "dup")
	if !errors.Is(s.Snapshot("v", "dup"), ErrExists) {
		t.Fatal("want ErrExists on duplicate snapshot")
	}
	// Baseline is taken only after the calls allowed to write records;
	// every call below is an error path and must append nothing.
	recordsBefore := s.lg.nextSeq - 1
	if !errors.Is(s.DeleteSnapshot("ghost"), ErrNotFound) {
		t.Fatal("want ErrNotFound deleting missing snapshot")
	}
	if !errors.Is(s.Clone("ghost", "z"), ErrNotFound) {
		t.Fatal("want ErrNotFound cloning missing snapshot")
	}
	if !errors.Is(s.DeleteVolume("ghost"), ErrNotFound) {
		t.Fatal("want ErrNotFound deleting missing volume")
	}
	if !errors.Is(s.Write("ghost", 0, nil), ErrNotFound) {
		t.Fatal("want ErrNotFound writing missing volume")
	}
	// Re-check the range/exists paths against the same baseline.
	if !errors.Is(s.Write("v", 4, []byte("x")), ErrRange) {
		t.Fatal("want ErrRange on lbn out of range")
	}
	if !errors.Is(s.CreateVolume("v", 4), ErrExists) {
		t.Fatal("want ErrExists on duplicate volume")
	}
	if recordsBefore != s.lg.nextSeq-1 {
		t.Fatalf("error path wrote %d log records", s.lg.nextSeq-1-recordsBefore)
	}

	// Reopen must be clean after only-failed calls.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(fsys); err != nil {
		t.Fatalf("reopen after failed calls: %v", err)
	}
}

func TestInPlaceOverwriteAndDiscard(t *testing.T) {
	s, _ := newTestStore(t)
	defer s.Close()
	if err := s.CreateVolume("v", 2); err != nil {
		t.Fatal(err)
	}
	_ = s.Write("v", 0, []byte("first"))
	expectUsed(t, s, 1)
	_ = s.Write("v", 0, []byte("second")) // exclusive -> in place
	expectUsed(t, s, 1)
	if st := s.Stats(); st.InPlaceWrites != 1 || st.AllocatingWrites != 1 {
		t.Fatalf("stats = %+v", st)
	}
	expectData(t, s, "v", 0, []byte("second"))

	_ = s.Snapshot("v", "s")
	_ = s.Write("v", 0, []byte("third")) // shared -> new allocation
	expectUsed(t, s, 2)
	expectData(t, s, "s", 0, []byte("second"))
	expectData(t, s, "v", 0, []byte("third"))

	// Discard a block the head exclusively owns: the pbn is freed.
	_ = s.Write("v", 1, []byte("one"))
	expectUsed(t, s, 3)
	if err := s.Discard("v", 1); err != nil {
		t.Fatal(err)
	}
	expectUsed(t, s, 2)
	expectZero(t, s, "v", 1)
	// Idempotent discard.
	if err := s.Discard("v", 1); err != nil {
		t.Fatal(err)
	}
	// Next allocation reuses the freed smallest pbn.
	_ = s.Write("v", 1, []byte("again"))
	expectPBN(t, s, "v", 1, 2) // pbns 0,1 used; 2 was freed
}

func TestDiffSemantics(t *testing.T) {
	s, _ := newTestStore(t)
	defer s.Close()
	_ = s.CreateVolume("v", 4)
	_ = s.Write("v", 0, []byte("x"))
	_ = s.Snapshot("v", "a")

	// Write-then-discard with no data underneath: must not appear in Diff.
	_ = s.Write("v", 1, []byte("y"))
	if err := s.Discard("v", 1); err != nil {
		t.Fatal(err)
	}
	expectDiff(t, s, "a", "v", nil)

	// Same content, different physical block: must be reported. Snapshot a
	// holds lbn2 at one pbn; allocate a fresh pbn with identical content.
	_ = s.Write("v", 2, []byte("same"))
	_ = s.Snapshot("v", "b")
	_ = s.Discard("v", 2)
	_ = s.Write("v", 2, []byte("same"))
	// b still holds the original pbn; v's head holds a new one.
	d, err := s.Diff("b", "v")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, x := range d {
		if x == 2 {
			found = true
		}
	}
	if !found {
		t.Fatalf("same-content/different-pbn block not reported: %v", d)
	}
	// Layers on different ancestor chains still compare resolved contents.
	_ = s.Clone("a", "w")
	d2, err := s.Diff("b", "w")
	if err != nil {
		t.Fatal(err)
	}
	// b resolves lbn0->pbn0 like w, lbn2 (unique to b) must appear.
	found = false
	for _, x := range d2 {
		if x == 2 {
			found = true
		}
	}
	if !found {
		t.Fatalf("cross-chain diff missing lbn2: %v", d2)
	}
}

func TestNoBlockContentInLog(t *testing.T) {
	s, fsys := newTestStore(t)
	defer s.Close()
	_ = s.CreateVolume("v", 2)
	_ = s.Write("v", 0, []byte("SECRET-CONTENT-123"))
	_ = s.Snapshot("v", "s")
	_ = s.Clone("s", "w")
	raw := fsys.Snapshot(s.logName)
	if bytes.Contains(raw, []byte("SECRET-CONTENT-123")) {
		t.Fatal("block content leaked into the log")
	}
	if bytes.Contains([]byte(s.DebugString()), []byte("SECRET-CONTENT-123")) {
		t.Fatal("block content leaked into diagnostics")
	}
}

func TestReopenPreservesEverything(t *testing.T) {
	s, fsys := newTestStore(t)
	_ = s.CreateVolume("v", 4)
	_ = s.Write("v", 0, []byte("a"))
	_ = s.Write("v", 1, []byte("b"))
	_ = s.Snapshot("v", "s1")
	_ = s.Write("v", 1, []byte("b2"))
	_ = s.Discard("v", 0)
	_ = s.Clone("s1", "w")
	usedBefore := s.PhysicalBlocksUsed()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(fsys)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if s2.PhysicalBlocksUsed() != usedBefore {
		t.Fatalf("after reopen used=%d want %d", s2.PhysicalBlocksUsed(), usedBefore)
	}
	expectPBN(t, s2, "s1", 0, 0)
	expectPBN(t, s2, "s1", 1, 1)
	expectZero(t, s2, "v", 0)
	// h2's lbn1 write allocated pbn2; pbn1 stays with s1.
	expectPBN(t, s2, "v", 1, 2)
	expectPBN(t, s2, "w", 1, 1)
	if s2.refs[1] != 1 {
		t.Fatalf("pbn1 refs=%d want 1", s2.refs[1])
	}
	if _, err := s2.Diff("s1", "w"); err != nil {
		t.Fatal(err)
	}
}

func TestClosedStore(t *testing.T) {
	s, _ := newTestStore(t)
	_ = s.CreateVolume("v", 1)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.Write("v", 0, nil), ErrClosed) {
		t.Fatal("want ErrClosed after close")
	}
	if _, err := s.Read("v", 0); !errors.Is(err, ErrClosed) {
		t.Fatal("want ErrClosed after close")
	}
}
