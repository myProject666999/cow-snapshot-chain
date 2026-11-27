package cow

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
)

// Log wire format.
//
//	File header: magic(8) + version(1)
//	Record frame: be32 bodyLen | body | crc32(body)(4)
//	body: uvarint(seq) | type(1) | type-specific payload
//
// A frame whose length header or body is truncated by EOF is a torn tail
// record and silently dropped. A checksum failure on a record that has more
// data after it is reported as ErrCorrupt; a checksum failure on the final
// record is treated as a torn tail as well.
const (
	logFileName = "cow.log"

	logVersion1 uint8 = 1
	logVersion2 uint8 = 2
)

var (
	logMagic  = []byte("COWLOG01")
	headerLen = int64(len(logMagic) + 1)

	crcTable = crc32.MakeTable(crc32.IEEE)

	// Sentinel errors mandated by the specification.
	ErrRange              = errors.New("cow: block number out of range")
	ErrExists             = errors.New("cow: name already exists")
	ErrNotFound           = errors.New("cow: not found")
	ErrCorrupt            = errors.New("cow: corrupt log")
	ErrUnsupportedVersion = errors.New("cow: unsupported log version")
	ErrInjectedCrash      = errors.New("cow: crash injected")
)

// Record type tags. The four logical record families described in the
// specification (write / snapshot / clone / delete) use the following tags:
// write family: recCreate, recWrite, recDiscard;
// snapshot:     recSnapshot;
// clone:        recClone (version 2 only);
// delete:       recDeleteVolume, recDeleteIntent, recDeleteDone.
const (
	recCreate       byte = 1
	recWrite        byte = 2
	recDiscard      byte = 3
	recSnapshot     byte = 4
	recClone        byte = 5
	recDeleteVolume byte = 6
	recDeleteIntent byte = 7
	recDeleteDone   byte = 8
)

// mergeEntry is one layer entry carried inside a delete-intent record.
type mergeEntry struct {
	LBN  uint64
	Hole bool
	PBN  uint64
}

// childMerge is the slice of a deleted layer's entries that must be merged
// into one child layer.
type childMerge struct {
	Child   string
	Entries []mergeEntry
}

// deletePlan is the full, self-describing plan carried by a delete-intent
// record. Redo needs nothing but this structure.
type deletePlan struct {
	Layer    string
	Parent   string // empty when the deleted layer has no parent
	Children []childMerge
}

// rec is one decoded log record. Only the fields relevant to typ are set.
type rec struct {
	typ byte
	seq uint64

	// write-family / common fields
	layer   string
	lbn     uint64
	pbn     uint64
	nblocks uint64

	// write: what the head mapped lbn to before the write.
	hadOld  bool
	oldHole bool
	oldPbn  uint64

	// discard
	hadEntry bool
	oldPbnD  uint64

	// snapshot
	volume   string
	oldHead  string
	snapName string
	newHead  string

	// clone / delete-volume
	head   string
	parent string

	// delete intent
	plan *deletePlan
}

func appendUvar(b []byte, v uint64) []byte {
	var buf [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(buf[:], v)
	return append(b, buf[:n]...)
}

func appendStr(b []byte, s string) []byte {
	b = appendUvar(b, uint64(len(s)))
	return append(b, s...)
}

func appendBool(b []byte, v bool) []byte {
	if v {
		return append(b, 1)
	}
	return append(b, 0)
}

// encoder turns a rec into its type-specific payload (without the sequence
// number, which the logger prepends at append time).
func encodePayload(r rec) []byte {
	b := []byte{r.typ}
	switch r.typ {
	case recCreate:
		b = appendStr(b, r.layer)
		b = appendUvar(b, r.nblocks)
	case recWrite:
		b = appendStr(b, r.layer)
		b = appendUvar(b, r.lbn)
		b = appendUvar(b, r.pbn)
		b = appendBool(b, r.hadOld)
		if r.hadOld {
			b = appendBool(b, r.oldHole)
			if !r.oldHole {
				b = appendUvar(b, r.oldPbn)
			}
		}
	case recDiscard:
		b = appendStr(b, r.layer)
		b = appendUvar(b, r.lbn)
		b = appendBool(b, r.hadEntry)
		if r.hadEntry {
			b = appendUvar(b, r.oldPbnD)
		}
	case recSnapshot:
		b = appendStr(b, r.volume)
		b = appendStr(b, r.oldHead)
		b = appendStr(b, r.snapName)
		b = appendStr(b, r.newHead)
	case recClone:
		b = appendStr(b, r.volume)
		b = appendStr(b, r.head)
		b = appendStr(b, r.parent)
		b = appendUvar(b, r.nblocks)
	case recDeleteVolume:
		b = appendStr(b, r.volume)
		b = appendStr(b, r.head)
	case recDeleteIntent:
		p := r.plan
		b = appendStr(b, p.Layer)
		b = appendBool(b, p.Parent != "")
		if p.Parent != "" {
			b = appendStr(b, p.Parent)
		}
		b = appendUvar(b, uint64(len(p.Children)))
		for _, c := range p.Children {
			b = appendStr(b, c.Child)
			b = appendUvar(b, uint64(len(c.Entries)))
			for _, e := range c.Entries {
				b = appendUvar(b, e.LBN)
				b = appendBool(b, e.Hole)
				if !e.Hole {
					b = appendUvar(b, e.PBN)
				}
			}
		}
	case recDeleteDone:
		b = appendStr(b, r.layer)
	default:
		panic("cow: unknown record type")
	}
	return b
}

// decoder consumes a payload body.
type decoder struct {
	body []byte
	err  error
}

func (d *decoder) uvar() uint64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Uvarint(d.body)
	if n <= 0 {
		d.err = ErrCorrupt
		return 0
	}
	d.body = d.body[n:]
	return v
}

func (d *decoder) str() string {
	n := d.uvar()
	if d.err != nil || n > uint64(len(d.body)) {
		d.err = ErrCorrupt
		return ""
	}
	s := string(d.body[:n])
	d.body = d.body[n:]
	return s
}

func (d *decoder) boolean() bool {
	if d.err != nil {
		return false
	}
	if len(d.body) == 0 {
		d.err = ErrCorrupt
		return false
	}
	v := d.body[0]
	if v > 1 {
		d.err = ErrCorrupt
		return false
	}
	d.body = d.body[1:]
	return v == 1
}

func (d *decoder) byteVal() byte {
	if d.err != nil || len(d.body) == 0 {
		d.err = ErrCorrupt
		return 0
	}
	v := d.body[0]
	d.body = d.body[1:]
	return v
}

func decodePayload(typ byte, payload []byte) (rec, error) {
	d := &decoder{body: payload}
	r := rec{typ: typ}
	switch typ {
	case recCreate:
		r.layer = d.str()
		r.nblocks = d.uvar()
	case recWrite:
		r.layer = d.str()
		r.lbn = d.uvar()
		r.pbn = d.uvar()
		r.hadOld = d.boolean()
		if r.hadOld {
			r.oldHole = d.boolean()
			if !r.oldHole {
				r.oldPbn = d.uvar()
			}
		}
	case recDiscard:
		r.layer = d.str()
		r.lbn = d.uvar()
		r.hadEntry = d.boolean()
		if r.hadEntry {
			r.oldPbnD = d.uvar()
		}
	case recSnapshot:
		r.volume = d.str()
		r.oldHead = d.str()
		r.snapName = d.str()
		r.newHead = d.str()
	case recClone:
		r.volume = d.str()
		r.head = d.str()
		r.parent = d.str()
		r.nblocks = d.uvar()
	case recDeleteVolume:
		r.volume = d.str()
		r.head = d.str()
	case recDeleteIntent:
		p := &deletePlan{}
		p.Layer = d.str()
		hasParent := d.boolean()
		if hasParent {
			p.Parent = d.str()
		}
		nc := d.uvar()
		// Bound allocation against the remaining bytes so a corrupt count
		// cannot trigger a huge allocation.
		if nc > uint64(len(d.body))+1 {
			return r, ErrCorrupt
		}
		for i := uint64(0); i < nc; i++ {
			cm := childMerge{Child: d.str()}
			ne := d.uvar()
			if ne > uint64(len(d.body))+1 {
				return r, ErrCorrupt
			}
			for j := uint64(0); j < ne; j++ {
				e := mergeEntry{LBN: d.uvar(), Hole: d.boolean()}
				if !e.Hole {
					e.PBN = d.uvar()
				}
				cm.Entries = append(cm.Entries, e)
			}
			p.Children = append(p.Children, cm)
		}
		r.plan = p
	case recDeleteDone:
		r.layer = d.str()
	default:
		return r, ErrCorrupt
	}
	if d.err != nil {
		return r, d.err
	}
	if len(d.body) != 0 {
		return r, ErrCorrupt
	}
	return r, nil
}

// logger owns the on-disk log file.
type logger struct {
	file    File
	version uint8
	nextSeq uint64
	offset  int64
}

// openLog opens or creates the log and returns it together with every
// successfully decoded record. Torn tail records are discarded.
func openLog(fsys FS, name string) (*logger, []rec, error) {
	f, err := fsys.OpenFile(name, true)
	if err != nil {
		return nil, nil, err
	}
	size, err := f.Size()
	if err != nil {
		return nil, nil, err
	}
	if size == 0 {
		hdr := make([]byte, headerLen)
		copy(hdr, logMagic)
		hdr[len(logMagic)] = logVersion2
		if _, err := f.WriteAt(hdr, 0); err != nil {
			return nil, nil, err
		}
		if err := f.Sync(); err != nil {
			return nil, nil, err
		}
		size = headerLen
	}
	if size < headerLen {
		return nil, nil, ErrCorrupt
	}
	hdr := make([]byte, headerLen)
	if _, err := f.ReadAt(hdr, 0); err != nil {
		return nil, nil, err
	}
	for i := range logMagic {
		if hdr[i] != logMagic[i] {
			return nil, nil, ErrCorrupt
		}
	}
	version := hdr[len(logMagic)]
	if version < logVersion1 {
		return nil, nil, ErrCorrupt
	}
	if version > logVersion2 {
		return nil, nil, ErrUnsupportedVersion
	}

	// Scan frames in a single pass. The first frame whose length header or
	// body is truncated, or whose checksum is wrong, ends the scan: if any
	// data follows it that still parses as a frame, the damage is mid-log
	// (ErrCorrupt); otherwise it is a torn tail and is dropped.
	var recs []rec
	off := headerLen
	goodEnd := headerLen
	for off < size {
		if size-off < 4 {
			break // torn length header
		}
		lenBuf := make([]byte, 4)
		if _, err := f.ReadAt(lenBuf, off); err != nil {
			return nil, nil, err
		}
		frameLen := int64(binary.BigEndian.Uint32(lenBuf))
		if frameLen < 4 {
			// The length header itself is fully present but claims an
			// impossible size: this is corruption, not a torn write.
			return nil, nil, ErrCorrupt
		}
		if off+4+frameLen > size {
			break // torn frame body: incomplete tail, dropped below
		}
		frame := make([]byte, frameLen)
		if _, err := f.ReadAt(frame, off+4); err != nil {
			return nil, nil, err
		}
		bodyLen := frameLen - 4
		body := frame[:bodyLen]
		if binary.BigEndian.Uint32(frame[bodyLen:]) != crc32.Checksum(body, crcTable) {
			break // bad checksum: check below whether this is mid-log
		}
		seq, n := binary.Uvarint(body)
		if n <= 0 || n >= len(body) {
			return nil, nil, ErrCorrupt
		}
		rest := body[n:]
		typ := rest[0]
		if version == logVersion1 && typ == recClone {
			// Version 1 has no clone record.
			return nil, nil, ErrCorrupt
		}
		r, err := decodePayload(typ, rest[1:])
		if err != nil {
			// The frame is complete and checksum-valid but its payload is
			// nonsense: corruption, never a torn tail.
			return nil, nil, err
		}
		r.seq = seq
		recs = append(recs, r)
		off += 4 + frameLen
		goodEnd = off
	}

	// If the scan stopped early, try to parse another frame from the
	// remaining bytes (starting after the damaged frame). Success means the
	// damage was mid-log, not a torn tail.
	if goodEnd < size {
		var probeOff int64
		// Recompute the offset just past the frame that failed to parse.
		if size-off >= 4 {
			lenBuf := make([]byte, 4)
			if _, err := f.ReadAt(lenBuf, off); err == nil {
				frameLen := int64(binary.BigEndian.Uint32(lenBuf))
				if frameLen >= 4 && off+4+frameLen <= size {
					probeOff = off + 4 + frameLen
				}
			}
		}
		if probeOff > 0 && size-probeOff >= 4 {
			lenBuf := make([]byte, 4)
			if _, err := f.ReadAt(lenBuf, probeOff); err == nil {
				frameLen := int64(binary.BigEndian.Uint32(lenBuf))
				if frameLen >= 4 && probeOff+4+frameLen <= size {
					frame := make([]byte, frameLen)
					if _, err := f.ReadAt(frame, probeOff+4); err == nil {
						bodyLen := frameLen - 4
						if binary.BigEndian.Uint32(frame[bodyLen:]) == crc32.Checksum(frame[:bodyLen], crcTable) {
							return nil, nil, ErrCorrupt
						}
					}
				}
			}
		}
	}

	// Sequence numbers must start at 1 and be strictly consecutive.
	for i, r := range recs {
		if r.seq != uint64(i+1) {
			return nil, nil, ErrCorrupt
		}
	}

	lg := &logger{
		file:    f,
		version: version,
		nextSeq: uint64(len(recs)) + 1,
		offset:  goodEnd,
	}
	return lg, recs, nil
}

// append writes one record frame and syncs it.
func (l *logger) append(r rec) error {
	payload := encodePayload(r)
	body := appendUvar(nil, l.nextSeq)
	body = append(body, payload...)
	crc := crc32.Checksum(body, crcTable)
	frame := make([]byte, 4+len(body)+4)
	binary.BigEndian.PutUint32(frame[:4], uint32(len(body)+4))
	copy(frame[4:], body)
	binary.BigEndian.PutUint32(frame[4+len(body):], crc)
	if _, err := l.file.WriteAt(frame, l.offset); err != nil {
		return err
	}
	if err := l.file.Sync(); err != nil {
		return err
	}
	l.offset += int64(len(frame))
	l.nextSeq++
	return nil
}

// upgradeToVersion2 rewrites the header byte once a version-2-only record
// (clone) is about to be appended to a version-1 log.
func (l *logger) upgradeToVersion2() error {
	if l.version >= logVersion2 {
		return nil
	}
	if _, err := l.file.WriteAt([]byte{logVersion2}, int64(len(logMagic))); err != nil {
		return err
	}
	if err := l.file.Sync(); err != nil {
		return err
	}
	l.version = logVersion2
	return nil
}
