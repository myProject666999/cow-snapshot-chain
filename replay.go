package cow

import "sort"

// replay reconstructs all layers, reference counts and the set of physical
// blocks from log records. Reference counts are not maintained record by
// record: after every mapping has been rebuilt they are derived from the
// complete layer graph, which makes replay order-independent and immune
// to double counting. Any delete-snapshot with an intent record but no
// matching completion record is redone.
func (s *Store) replay(recs []rec) error {
	pending := map[string]*deletePlan{}
	for _, r := range recs {
		switch r.typ {
		case recCreate:
			s.layers[r.layer] = &layer{
				name:     r.layer,
				nblocks:  r.nblocks,
				entries:  map[uint64]uint64{},
				children: map[string]bool{},
			}
			volName := volumeOfHead(r.layer)
			s.volumes[volName] = &volume{name: volName, head: r.layer, nblocks: r.nblocks}
			s.volSeq[volName] = seqOfHead(r.layer)

		case recWrite:
			l := s.layers[r.layer]
			if l == nil {
				return ErrCorrupt
			}
			if old, ok := l.entries[r.lbn]; ok && old != holePBN {
				// Overwrite in place (refs==1 at the time): same mapping,
				// no structural change.
			}
			l.entries[r.lbn] = r.pbn

		case recDiscard:
			l := s.layers[r.layer]
			if l == nil {
				return ErrCorrupt
			}
			l.entries[r.lbn] = holePBN

		case recSnapshot:
			old := s.layers[r.oldHead]
			if old == nil {
				return ErrCorrupt
			}
			old.frozen = true
			s.layers[r.newHead] = &layer{
				name:     r.newHead,
				parent:   r.oldHead,
				nblocks:  old.nblocks,
				entries:  map[uint64]uint64{},
				children: map[string]bool{},
			}
			old.children[r.newHead] = true
			vol := s.volumes[r.volume]
			if vol == nil {
				return ErrCorrupt
			}
			vol.head = r.newHead
			s.volSeq[r.volume] = seqOfHead(r.newHead)
			s.snapshots[r.snapName] = r.oldHead
			s.layerSnap[r.oldHead] = r.snapName

		case recClone:
			parent := s.layers[r.parent]
			if parent == nil {
				return ErrCorrupt
			}
			s.layers[r.head] = &layer{
				name:     r.head,
				parent:   r.parent,
				nblocks:  r.nblocks,
				entries:  map[uint64]uint64{},
				children: map[string]bool{},
			}
			parent.children[r.head] = true
			s.volumes[r.volume] = &volume{name: r.volume, head: r.head, nblocks: r.nblocks}
			s.volSeq[r.volume] = seqOfHead(r.head)

		case recDeleteVolume:
			if l := s.layers[r.head]; l != nil {
				if l.parent != "" {
					if p := s.layers[l.parent]; p != nil {
						delete(p.children, l.name)
					}
				}
				delete(s.layers, r.head)
			}
			delete(s.volumes, r.volume)
			delete(s.volSeq, r.volume)

		case recDeleteIntent:
			pending[r.plan.Layer] = r.plan

		case recDeleteDone:
			// A committed deletion: converge the graph right away so the
			// deleted layer and its mappings do not survive replay.
			plan, ok := pending[r.layer]
			if !ok {
				// Intent record was torn off the tail; a done without an
				// intent cannot be acted upon safely.
				return ErrCorrupt
			}
			snapName := s.layerSnap[r.layer]
			if err := s.redoPlan(plan, snapName); err != nil {
				return err
			}
			delete(pending, r.layer)

		default:
			return ErrCorrupt
		}
	}

	// Finish any deletion whose completion record never landed, BEFORE
	// reference counts are computed. Recovery only mutates the layer graph;
	// refs are then derived once from the converged graph, which makes redo
	// idempotent and immune to double counting even if a previous crash
	// happened mid-merge.
	if len(pending) > 0 {
		names := make([]string, 0, len(pending))
		for n := range pending {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			plan := pending[n]
			snapName := s.layerSnap[plan.Layer]
			if err := s.redoPlan(plan, snapName); err != nil {
				return err
			}
			if err := s.lg.append(rec{typ: recDeleteDone, layer: plan.Layer}); err != nil {
				return err
			}
			s.stats.RedoPlans++
			s.emit(EventRedo, plan.Layer, 0, 0)
		}
	}

	// Recompute physical-block reference counts from the surviving graph.
	refs := map[uint64]int{}
	for _, l := range s.layers {
		for _, pbn := range l.entries {
			if pbn != holePBN {
				refs[pbn]++
			}
		}
	}
	s.refs = refs
	return nil
}

// volumeOfHead recovers the volume name from a head-layer name
// ("volume#h3" -> "volume").
func volumeOfHead(head string) string {
	for i := len(head) - 1; i >= 0; i-- {
		if head[i] == '#' {
			return head[:i]
		}
	}
	return head
}

// seqOfHead recovers the sequence number from a head-layer name
// ("volume#h3" -> 3).
func seqOfHead(head string) int {
	hash := -1
	for i := len(head) - 1; i >= 0; i-- {
		if head[i] == '#' {
			hash = i
			break
		}
	}
	if hash < 0 || hash+2 >= len(head) || head[hash+1] != 'h' {
		return 1
	}
	n := 0
	for _, c := range head[hash+2:] {
		if c < '0' || c > '9' {
			return 1
		}
		n = n*10 + int(c-'0')
	}
	if n == 0 {
		return 1
	}
	return n
}
