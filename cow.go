package cow

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// holePBN marks a hole entry in a layer map. A hole reads as all-zero and
// masks any entry with the same logical block number in an ancestor layer.
const holePBN = ^uint64(0)

// layer is one node of the copy-on-write tree: a map of logical block
// numbers to physical block numbers (or holes), plus a parent link. Frozen
// layers are named snapshots; writable layers are volume heads.
type layer struct {
	name     string
	parent   string // "" means no parent (root of a tree)
	frozen   bool
	nblocks  uint64
	entries  map[uint64]uint64
	children map[string]bool
}

// volume is a named writable head together with its logical size.
type volume struct {
	name    string
	head    string
	nblocks uint64
}

// CrashPoint identifies an injectable crash location inside
// DeleteSnapshot.
type CrashPoint string

const (
	// CrashAfterIntent fires after the delete-intent record is durable and
	// before any child layer is merged.
	CrashAfterIntent CrashPoint = "delete_snapshot.after_intent"
	// CrashAfterFirstChild fires after the first child layer has been
	// merged, before the second child is touched.
	CrashAfterFirstChild CrashPoint = "delete_snapshot.after_first_child"
	// CrashBeforeDone fires after the merge, reparenting and reference
	// release are finished, just before the completion record is logged.
	CrashBeforeDone CrashPoint = "delete_snapshot.before_done"
)

// CrashHook is consulted at the injectable crash points. Returning true
// aborts the operation as if the process crashed: the store is marked
// broken and closed, and only the records already synced to the log remain.
type CrashHook func(point CrashPoint, snapshot string) bool

// Event is a diagnostic notification used by counting hooks. Events carry
// layer names and block numbers only; block contents are never reported.
type Event string

const (
	EventWrite          Event = "write"
	EventDiscard        Event = "discard"
	EventSnapshot       Event = "snapshot"
	EventClone          Event = "clone"
	EventDeleteSnapshot Event = "delete_snapshot"
	EventDeleteVolume   Event = "delete_volume"
	EventMergeEntry     Event = "merge_entry"
	EventRedo           Event = "redo"
)

// EventHook receives one notification per state-changing step. The unused
// numeric arguments are zero for events without block context.
type EventHook func(ev Event, layerName string, lbn uint64, pbn uint64)

// Stats holds coarse operation counters for offline diagnostics.
type Stats struct {
	Reads             int
	Writes            int
	InPlaceWrites     int
	AllocatingWrites  int
	Discards          int
	Snapshots         int
	Clones            int
	DeleteSnapshots   int
	DeleteVolumes     int
	RedoPlans         int
	RedoMergedEntries int
	MergedEntries     int
	LogRecords        int
}

// Option configures a Store at open time.
type Option func(*Store)

// WithCrashHook installs a crash injection hook.
func WithCrashHook(h CrashHook) Option {
	return func(s *Store) { s.crash = h }
}

// WithEventHook installs a counting/diagnostic hook.
func WithEventHook(h EventHook) Option {
	return func(s *Store) { s.events = h }
}

// Store is the in-memory block device with persisted metadata.
type Store struct {
	mu sync.Mutex

	lg      *logger
	fsys    FS
	logName string

	layers    map[string]*layer
	volumes   map[string]*volume
	snapshots map[string]string // snapshot name -> layer name
	layerSnap map[string]string // layer name -> snapshot name
	refs      map[uint64]int    // physical block number -> reference count
	blocks    map[uint64][]byte // physical block number -> content (memory only)
	volSeq    map[string]int    // volume name -> head sequence counter

	closed bool
	crash  CrashHook
	events EventHook
	stats  Stats
}

// Open opens (or creates) a store backed by fsys using the default log
// file name. Metadata is replayed before Open returns; any delete-snapshot
// operation left unfinished by a previous crash is redone to completion.
func Open(fsys FS, opts ...Option) (*Store, error) {
	return OpenNamed(fsys, logFileName, opts...)
}

// OpenNamed is Open with an explicit log file name.
func OpenNamed(fsys FS, name string, opts ...Option) (*Store, error) {
	lg, recs, err := openLog(fsys, name)
	if err != nil {
		return nil, err
	}
	s := &Store{
		lg:        lg,
		fsys:      fsys,
		logName:   name,
		layers:    map[string]*layer{},
		volumes:   map[string]*volume{},
		snapshots: map[string]string{},
		layerSnap: map[string]string{},
		refs:      map[uint64]int{},
		blocks:    map[uint64][]byte{},
		volSeq:    map[string]int{},
	}
	for _, o := range opts {
		o(s)
	}
	s.stats.LogRecords = len(recs)
	if err := s.replay(recs); err != nil {
		return nil, err
	}
	return s, nil
}

// Close releases the underlying log file.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	s.closed = true
	return s.lg.file.Close()
}

// Stats returns a copy of the operation counters.
func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// PhysicalBlocksUsed reports how many physical blocks currently have a
// non-zero reference count.
func (s *Store) PhysicalBlocksUsed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.refs {
		if c > 0 {
			n++
		}
	}
	return n
}

func validateName(name string) bool {
	if name == "" || strings.ContainsRune(name, '#') {
		return false
	}
	return true
}

func headName(volume string, seq int) string {
	return fmt.Sprintf("%s#h%d", volume, seq)
}

func (s *Store) emit(ev Event, layerName string, lbn, pbn uint64) {
	if s.events != nil {
		s.events(ev, layerName, lbn, pbn)
	}
}

func (s *Store) checkOpen() error {
	if s.closed {
		return ErrClosed
	}
	return nil
}

// alloc returns the smallest-numbered free physical block.
func (s *Store) alloc() uint64 {
	for p := uint64(0); ; p++ {
		if s.refs[p] == 0 {
			s.refs[p] = 1
			return p
		}
	}
}

func (s *Store) release(pbn uint64) {
	if pbn == holePBN {
		return
	}
	s.refs[pbn]--
	if s.refs[pbn] <= 0 {
		delete(s.refs, pbn)
		delete(s.blocks, pbn)
	}
}

// CreateVolume creates a volume of nblocks logical blocks with an empty
// writable head layer.
func (s *Store) CreateVolume(name string, nblocks uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpen(); err != nil {
		return err
	}
	if !validateName(name) {
		return ErrExists
	}
	if _, ok := s.volumes[name]; ok {
		return ErrExists
	}
	if _, ok := s.snapshots[name]; ok {
		return ErrExists
	}
	if nblocks == 0 {
		return ErrRange
	}
	seq := 1
	s.volSeq[name] = seq
	head := headName(name, seq)
	if err := s.lg.append(rec{typ: recCreate, layer: head, nblocks: nblocks}); err != nil {
		return err
	}
	s.layers[head] = &layer{
		name:     head,
		nblocks:  nblocks,
		entries:  map[uint64]uint64{},
		children: map[string]bool{},
	}
	s.volumes[name] = &volume{name: name, head: head, nblocks: nblocks}
	return nil
}

// Write writes data to logical block lbn of volume's head layer. If the
// head already owns the block's physical block exclusively it is
// overwritten in place; otherwise a new physical block (the smallest free
// number) is allocated.
func (s *Store) Write(volumeName string, lbn uint64, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpen(); err != nil {
		return err
	}
	vol, ok := s.volumes[volumeName]
	if !ok {
		return ErrNotFound
	}
	if lbn >= vol.nblocks {
		return ErrRange
	}
	head := s.layers[vol.head]
	var pbn uint64
	inPlace := false
	var hadOld, oldHole bool
	var oldPbn uint64
	if old, ok := head.entries[lbn]; ok {
		hadOld = true
		if old == holePBN {
			oldHole = true
		} else {
			oldPbn = old
			if s.refs[old] == 1 {
				pbn = old
				inPlace = true
			}
		}
	}
	if !inPlace {
		// Allocate first but defer releasing any replaced shared mapping
		// until the log append succeeds, so a failed append needs no
		// reference restoration and never clears a still-mapped block.
		pbn = s.alloc()
	}
	if err := s.lg.append(rec{
		typ:     recWrite,
		layer:   head.name,
		lbn:     lbn,
		pbn:     pbn,
		hadOld:  hadOld,
		oldHole: oldHole,
		oldPbn:  oldPbn,
	}); err != nil {
		// Roll back only the fresh allocation; the head mapping is left
		// exactly as it was, so no old reference or content is disturbed.
		if !inPlace {
			s.release(pbn)
		}
		return err
	}
	if !inPlace {
		if hadOld && !oldHole {
			// Replacing a shared physical block: drop this head's old
			// reference only now that the new mapping is durably logged.
			s.release(oldPbn)
		}
		head.entries[lbn] = pbn
	}
	content := make([]byte, len(data))
	copy(content, data)
	s.blocks[pbn] = content
	s.stats.Writes++
	if inPlace {
		s.stats.InPlaceWrites++
	} else {
		s.stats.AllocatingWrites++
	}
	s.emit(EventWrite, head.name, lbn, pbn)
	return nil
}

// Discard writes a hole at lbn in the head layer. A physical block held
// exclusively by the discarded mapping is released.
func (s *Store) Discard(volumeName string, lbn uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpen(); err != nil {
		return err
	}
	vol, ok := s.volumes[volumeName]
	if !ok {
		return ErrNotFound
	}
	if lbn >= vol.nblocks {
		return ErrRange
	}
	head := s.layers[vol.head]
	old, ok := head.entries[lbn]
	if ok && old == holePBN {
		return nil // already a hole: state is already the requested one
	}
	hadOld := ok
	var oldPbn uint64
	if ok {
		oldPbn = old // never holePBN here
	}
	if err := s.lg.append(rec{
		typ:      recDiscard,
		layer:    head.name,
		lbn:      lbn,
		hadEntry: hadOld,
		oldPbnD:  oldPbn,
	}); err != nil {
		return err
	}
	// Only a physical mapping the head itself owned is released. A block
	// the head inherited from an ancestor keeps that ancestor's reference.
	if ok {
		s.release(old)
	}
	head.entries[lbn] = holePBN
	s.stats.Discards++
	s.emit(EventDiscard, head.name, lbn, oldPbn)
	return nil
}

// resolveStart maps a user-visible name to its starting layer. Volume
// names resolve to their head; snapshot names resolve to the frozen layer.
func (s *Store) resolveStart(name string) (*layer, error) {
	if vol, ok := s.volumes[name]; ok {
		return s.layers[vol.head], nil
	}
	if ln, ok := s.snapshots[name]; ok {
		return s.layers[ln], nil
	}
	if l, ok := s.layers[name]; ok {
		return l, nil
	}
	return nil, ErrNotFound
}

// Read reads logical block lbn. The head layer is searched first, then
// each ancestor; a hole or the absence of any entry yields a zero-length
// (all-zero) block.
func (s *Store) Read(name string, lbn uint64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	start, err := s.resolveStart(name)
	if err != nil {
		return nil, err
	}
	if lbn >= start.nblocks {
		return nil, ErrRange
	}
	for l := start; l != nil; l = s.layers[l.parent] {
		if pbn, ok := l.entries[lbn]; ok {
			if pbn == holePBN {
				return nil, nil
			}
			content := s.blocks[pbn]
			out := make([]byte, len(content))
			copy(out, content)
			s.stats.Reads++
			return out, nil
		}
		if l.parent == "" {
			break
		}
	}
	return nil, nil
}

// Snapshot freezes volume's head under name and installs a new empty head.
func (s *Store) Snapshot(volumeName, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpen(); err != nil {
		return err
	}
	vol, ok := s.volumes[volumeName]
	if !ok {
		return ErrNotFound
	}
	if !validateName(name) {
		return ErrExists
	}
	if _, ok := s.snapshots[name]; ok {
		return ErrExists
	}
	if _, ok := s.volumes[name]; ok {
		return ErrExists
	}
	oldHead := s.layers[vol.head]
	seq := s.volSeq[volumeName] + 1
	s.volSeq[volumeName] = seq
	newHeadName := headName(volumeName, seq)
	if err := s.lg.append(rec{
		typ:      recSnapshot,
		volume:   volumeName,
		oldHead:  oldHead.name,
		snapName: name,
		newHead:  newHeadName,
	}); err != nil {
		s.volSeq[volumeName]--
		return err
	}
	oldHead.frozen = true
	newHead := &layer{
		name:     newHeadName,
		parent:   oldHead.name,
		nblocks:  vol.nblocks,
		entries:  map[uint64]uint64{},
		children: map[string]bool{},
	}
	s.layers[newHeadName] = newHead
	oldHead.children[newHeadName] = true
	vol.head = newHeadName
	s.snapshots[name] = oldHead.name
	s.layerSnap[oldHead.name] = name
	s.stats.Snapshots++
	s.emit(EventSnapshot, oldHead.name, 0, 0)
	return nil
}

// Clone creates a new volume whose empty head has snapshot's frozen layer
// as its parent. One snapshot may be cloned any number of times.
func (s *Store) Clone(snapshotName, newVolume string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpen(); err != nil {
		return err
	}
	parentName, ok := s.snapshots[snapshotName]
	if !ok {
		return ErrNotFound
	}
	if !validateName(newVolume) {
		return ErrExists
	}
	if _, ok := s.volumes[newVolume]; ok {
		return ErrExists
	}
	if _, ok := s.snapshots[newVolume]; ok {
		return ErrExists
	}
	parent := s.layers[parentName]
	head := headName(newVolume, 1)
	// Clone records exist only from log version 2; upgrade an old log first.
	if err := s.lg.upgradeToVersion2(); err != nil {
		return err
	}
	if err := s.lg.append(rec{
		typ:     recClone,
		volume:  newVolume,
		head:    head,
		parent:  parent.name,
		nblocks: parent.nblocks,
	}); err != nil {
		return err
	}
	s.layers[head] = &layer{
		name:     head,
		parent:   parent.name,
		nblocks:  parent.nblocks,
		entries:  map[uint64]uint64{},
		children: map[string]bool{},
	}
	// The clone's head starts empty; the parent snapshot's mappings and
	// their references are untouched.
	parent.children[head] = true
	s.volumes[newVolume] = &volume{name: newVolume, head: head, nblocks: parent.nblocks}
	s.volSeq[newVolume] = 1
	s.stats.Clones++
	s.emit(EventClone, head, 0, 0)
	return nil
}

// sortedEntries returns a layer's (lbn, pbn) pairs ordered by lbn.
func sortedEntries(l *layer) []mergeEntry {
	lbns := make([]uint64, 0, len(l.entries))
	for k := range l.entries {
		lbns = append(lbns, k)
	}
	sort.Slice(lbns, func(i, j int) bool { return lbns[i] < lbns[j] })
	out := make([]mergeEntry, 0, len(lbns))
	for _, k := range lbns {
		v := l.entries[k]
		out = append(out, mergeEntry{LBN: k, Hole: v == holePBN, PBN: v})
	}
	return out
}

// buildDeletePlan constructs the self-describing merge plan for deleting
// a snapshot layer. Children and entries are ordered deterministically so
// redo needs no extra progress bookkeeping.
func (s *Store) buildDeletePlan(L *layer) *deletePlan {
	childNames := make([]string, 0, len(L.children))
	for c := range L.children {
		childNames = append(childNames, c)
	}
	sort.Strings(childNames)
	plan := &deletePlan{Layer: L.name, Parent: L.parent}
	all := sortedEntries(L)
	for _, c := range childNames {
		plan.Children = append(plan.Children, childMerge{Child: c, Entries: all})
	}
	return plan
}

// DeleteSnapshot deletes a snapshot atomically. Its entries are merged
// into every child layer (children that already map a block keep their
// own mapping), the children are reparented to the deleted layer's
// parent, and the deleted layer's own references are released.
func (s *Store) DeleteSnapshot(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpen(); err != nil {
		return err
	}
	layerName, ok := s.snapshots[name]
	if !ok {
		return ErrNotFound // no log written
	}
	L := s.layers[layerName]
	plan := s.buildDeletePlan(L)
	if err := s.lg.append(rec{typ: recDeleteIntent, plan: plan}); err != nil {
		return err
	}
	if s.crash != nil && s.crash(CrashAfterIntent, name) {
		return s.crashNow()
	}
	if err := s.mergePlan(plan, name); err != nil {
		return err
	}
	// Completion record: after this is durable the deletion is committed.
	if s.crash != nil && s.crash(CrashBeforeDone, name) {
		return s.crashNow()
	}
	if err := s.lg.append(rec{typ: recDeleteDone, layer: L.name}); err != nil {
		return err
	}
	s.stats.DeleteSnapshots++
	s.emit(EventDeleteSnapshot, L.name, 0, 0)
	return nil
}

// mergePlan performs the child merges, reparenting and reference release
// described by plan on the live store. It is idempotent: blocks the child
// already maps are never touched twice.
func (s *Store) mergePlan(plan *deletePlan, snapName string) error {
	L, ok := s.layers[plan.Layer]
	if !ok {
		// An earlier run already removed the layer; only the completion
		// record may be missing. Nothing left to do on the live path.
		return nil
	}
	merged, err := s.applyPlanToGraph(plan, snapName, false)
	if err != nil {
		return err
	}
	// Reference bookkeeping for the mappings moved into children and for
	// the mappings removed together with the deleted layer.
	for _, m := range merged {
		if m.pbn != holePBN {
			s.refs[m.pbn]++
		}
	}
	for _, pbn := range L.entries {
		if pbn != holePBN {
			s.release(pbn)
		}
	}
	delete(s.layers, L.name)
	delete(s.snapshots, snapName)
	delete(s.layerSnap, L.name)
	return nil
}

// mergedEntry records one mapping actually inserted into a child layer.
type mergedEntry struct {
	child string
	lbn   uint64
	pbn   uint64 // holePBN for holes
}

// redoPlan finishes an unfinished deletion during log replay. It only
// mutates the layer graph; reference counts are recomputed from the
// converged graph by the caller, so re-running after a mid-merge crash
// cannot double-count.
func (s *Store) redoPlan(plan *deletePlan, snapName string) error {
	if _, ok := s.layers[plan.Layer]; !ok {
		// The layer was removed by a previous recovery run but the crash
		// came before the completion record. The graph had already
		// converged (mergePlan removes the layer only after every child
		// merge and reparenting finished), so only bookkeeping remains.
		delete(s.snapshots, snapName)
		delete(s.layerSnap, plan.Layer)
		return nil
	}
	if _, err := s.applyPlanToGraph(plan, snapName, true); err != nil {
		return err
	}
	delete(s.layers, plan.Layer)
	delete(s.snapshots, snapName)
	delete(s.layerSnap, plan.Layer)
	return nil
}

// applyPlanToGraph merges entries into child layers and reparents them.
// It is purely structural and therefore idempotent. It returns the
// mappings that were newly inserted into children. The crash hook fires
// only on the live path (inRecover == false).
func (s *Store) applyPlanToGraph(plan *deletePlan, snapName string, inRecover bool) ([]mergedEntry, error) {
	var merged []mergedEntry
	L, layerPresent := s.layers[plan.Layer]
	for i, cm := range plan.Children {
		child, ok := s.layers[cm.Child]
		if !ok {
			// A child already removed by an earlier recovery run: nothing
			// to merge into.
			continue
		}
		for _, e := range cm.Entries {
			if _, exists := child.entries[e.LBN]; exists {
				continue // child's own mapping wins
			}
			if e.Hole {
				// Without any ancestor data a hole cannot mask anything,
				// so carrying it further is pointless.
				if plan.Parent == "" {
					continue
				}
				child.entries[e.LBN] = holePBN
			} else {
				child.entries[e.LBN] = e.PBN
			}
			pbn := e.PBN
			if e.Hole {
				pbn = holePBN
			}
			merged = append(merged, mergedEntry{child: child.name, lbn: e.LBN, pbn: pbn})
			if inRecover {
				s.stats.RedoMergedEntries++
			} else {
				s.stats.MergedEntries++
			}
			s.emit(EventMergeEntry, child.name, e.LBN, pbn)
		}
		if i == 0 && !inRecover && s.crash != nil && s.crash(CrashAfterFirstChild, snapName) {
			return nil, s.crashNow()
		}
	}
	// Reparent every surviving child to the deleted layer's parent.
	for _, cm := range plan.Children {
		child, ok := s.layers[cm.Child]
		if !ok {
			continue
		}
		if layerPresent {
			delete(L.children, cm.Child)
		}
		child.parent = plan.Parent
		if plan.Parent != "" {
			if p := s.layers[plan.Parent]; p != nil {
				p.children[cm.Child] = true
			}
		}
	}
	// Detach the deleted layer from its own parent, so a later deletion of
	// the parent does not keep a dangling child reference.
	if layerPresent && L.parent != "" {
		if p := s.layers[L.parent]; p != nil {
			delete(p.children, L.name)
		}
	}
	return merged, nil
}

// crashNow marks the store unusable and simulates process exit.
func (s *Store) crashNow() error {
	s.closed = true
	_ = s.lg.file.Close()
	return ErrInjectedCrash
}

// DeleteVolume removes a volume and releases the references held by its
// head layer only. Named snapshots below the head survive and stay
// readable and cloneable.
func (s *Store) DeleteVolume(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpen(); err != nil {
		return err
	}
	vol, ok := s.volumes[name]
	if !ok {
		return ErrNotFound
	}
	head := s.layers[vol.head]
	if err := s.lg.append(rec{typ: recDeleteVolume, volume: name, head: head.name}); err != nil {
		return err
	}
	for _, pbn := range head.entries {
		if pbn != holePBN {
			s.release(pbn)
		}
	}
	if head.parent != "" {
		delete(s.layers[head.parent].children, head.name)
	}
	delete(s.layers, head.name)
	delete(s.volumes, name)
	delete(s.volSeq, name)
	s.stats.DeleteVolumes++
	s.emit(EventDeleteVolume, head.name, 0, 0)
	return nil
}

// effectiveMap resolves a layer chain into lbn -> physical block number.
// A zero value means an all-zero block (hole or never-written). Each layer
// on the ancestor chain is scanned at most once.
func (s *Store) effectiveMap(start *layer) map[uint64]uint64 {
	out := map[uint64]uint64{}
	var chain []*layer
	for l := start; l != nil; l = s.layers[l.parent] {
		chain = append(chain, l)
		if l.parent == "" {
			break
		}
	}
	// Walk head -> root; the first entry encountered for each lbn wins.
	for _, l := range chain {
		for lbn, pbn := range l.entries {
			if _, done := out[lbn]; done {
				continue
			}
			if pbn == holePBN {
				out[lbn] = 0
			} else {
				out[lbn] = pbn
			}
		}
	}
	return out
}

// Diff reports logical blocks whose resolved physical block numbers
// differ between two layers (snapshots or volume heads). Holes and
// never-written blocks compare equal (both all-zero); block contents are
// not compared. The two layers need not share an ancestor chain.
func (s *Store) Diff(a, b string) ([]uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	la, err := s.resolveStart(a)
	if err != nil {
		return nil, err
	}
	lb, err := s.resolveStart(b)
	if err != nil {
		return nil, err
	}
	ma := s.effectiveMap(la)
	mb := s.effectiveMap(lb)
	seen := map[uint64]bool{}
	var diff []uint64
	for lbn, pa := range ma {
		seen[lbn] = true
		if pa != mb[lbn] {
			diff = append(diff, lbn)
		}
	}
	for lbn, pb := range mb {
		if seen[lbn] {
			continue
		}
		if pb != ma[lbn] {
			diff = append(diff, lbn)
		}
	}
	sort.Slice(diff, func(i, j int) bool { return diff[i] < diff[j] })
	return diff, nil
}

// DebugString renders the full metadata tree for diagnostics. Only layer
// names, logical block numbers, physical block numbers and reference
// counts appear; block contents are never included.
func (s *Store) DebugString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	names := make([]string, 0, len(s.layers))
	for n := range s.layers {
		names = append(names, n)
	}
	sort.Strings(names)
	b.WriteString("layers:\n")
	for _, n := range names {
		l := s.layers[n]
		kind := "head"
		if l.frozen {
			kind = "snapshot"
		}
		fmt.Fprintf(&b, "  layer %q [%s] parent=%q nblocks=%d entries:", n, kind, l.parent, l.nblocks)
		for _, e := range sortedEntries(l) {
			if e.Hole {
				fmt.Fprintf(&b, " lbn%d->hole", e.LBN)
			} else {
				fmt.Fprintf(&b, " lbn%d->pbn%d(refs=%d)", e.LBN, e.PBN, s.refs[e.PBN])
			}
		}
		childNames := make([]string, 0, len(l.children))
		for c := range l.children {
			childNames = append(childNames, c)
		}
		sort.Strings(childNames)
		fmt.Fprintf(&b, " children=%v\n", childNames)
	}
	volNames := make([]string, 0, len(s.volumes))
	for n := range s.volumes {
		volNames = append(volNames, n)
	}
	sort.Strings(volNames)
	b.WriteString("volumes:\n")
	for _, n := range volNames {
		v := s.volumes[n]
		fmt.Fprintf(&b, "  volume %q head=%q nblocks=%d\n", n, v.head, v.nblocks)
	}
	snapNames := make([]string, 0, len(s.snapshots))
	for n := range s.snapshots {
		snapNames = append(snapNames, n)
	}
	sort.Strings(snapNames)
	b.WriteString("snapshots:\n")
	for _, n := range snapNames {
		fmt.Fprintf(&b, "  snapshot %q -> layer %q\n", n, s.snapshots[n])
	}
	fmt.Fprintf(&b, "physical blocks in use: %d\n", s.usedLocked())
	return b.String()
}

func (s *Store) usedLocked() int {
	n := 0
	for _, c := range s.refs {
		if c > 0 {
			n++
		}
	}
	return n
}
