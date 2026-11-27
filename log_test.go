package cow

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"
)

// buildPopulatedLog creates a store exercising every record family and
// returns its raw log bytes.
func buildPopulatedLog(t *testing.T) (*Store, *MemFS, []byte) {
	t.Helper()
	fsys := NewMemFS()
	s, err := Open(fsys)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.CreateVolume("v", 4)
	_ = s.Write("v", 0, []byte("payload-zero"))
	_ = s.Write("v", 1, []byte("payload-one"))
	_ = s.Snapshot("v", "s")
	_ = s.Clone("s", "w")
	_ = s.Discard("w", 1)
	_ = s.DeleteVolume("w")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return s, fsys, fsys.Snapshot(logFileName)
}

func TestTornTailIsDropped(t *testing.T) {
	_, fsys, raw := buildPopulatedLog(t)

	// Truncate one byte at a time across the final frame; every cut must
	// reopen successfully with the torn tail discarded.
	for cut := 1; cut <= 8; cut++ {
		fsys.Replace(logFileName, raw[:len(raw)-cut])
		s, err := Open(fsys)
		if err != nil {
			t.Fatalf("cut %d: reopen: %v", cut, err)
		}
		// Appending after recovery must overwrite the torn tail cleanly.
		if err := s.CreateVolume("repair", 2); err != nil {
			t.Fatalf("cut %d: create after recovery: %v", cut, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		// And a further reopen must still be healthy.
		s2, err := Open(fsys)
		if err != nil {
			t.Fatalf("cut %d: second reopen: %v", cut, err)
		}
		if _, ok := s2.volumes["repair"]; !ok {
			t.Fatalf("cut %d: repaired volume missing", cut)
		}
		s2.Close()
	}
}

func TestTornLengthHeader(t *testing.T) {
	_, fsys, raw := buildPopulatedLog(t)
	// Leave only 1, 2, 3 bytes of the trailing frame's length header.
	for leave := 1; leave <= 3; leave++ {
		fsys.Replace(logFileName, raw[:headerLen+int64(leave)])
		s, err := Open(fsys)
		if err != nil {
			t.Fatalf("leave %d: %v", leave, err)
		}
		s.Close()
	}
}

func TestMidLogCorruption(t *testing.T) {
	_, fsys, raw := buildPopulatedLog(t)

	// Flip a byte in the middle frame's body, leaving valid frames after
	// it. The checksum must fail and the valid trailing frame makes this
	// mid-log corruption rather than a torn tail.
	mid := len(raw) / 2
	corrupt := append([]byte(nil), raw...)
	corrupt[mid] ^= 0xFF
	fsys.Replace(logFileName, corrupt)
	_, err := Open(fsys)
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("mid-log corruption: want ErrCorrupt, got %v", err)
	}

	// A corrupt CRC on the very last frame is a torn tail, not corruption.
	tailCorrupt := append([]byte(nil), raw...)
	tailCorrupt[len(tailCorrupt)-1] ^= 0xFF
	fsys.Replace(logFileName, tailCorrupt)
	s, err := Open(fsys)
	if err != nil {
		t.Fatalf("tail crc failure should be treated as torn: %v", err)
	}
	s.Close()
}

func TestBadMagicAndHeader(t *testing.T) {
	fsys := NewMemFS()
	fsys.Replace(logFileName, []byte("XXXXXXXX9"))
	if _, err := Open(fsys); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bad magic: want ErrCorrupt, got %v", err)
	}

	// A nonzero file shorter than the header is unusable.
	fsys.Replace(logFileName, []byte("COW"))
	if _, err := Open(fsys); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("short header: want ErrCorrupt, got %v", err)
	}
}

func TestVersionChecks(t *testing.T) {
	_, fsys, raw := buildPopulatedLog(t)

	// Bump the version byte beyond what this build understands.
	newer := append([]byte(nil), raw...)
	newer[len(logMagic)] = logVersion2 + 1
	fsys.Replace(logFileName, newer)
	if _, err := Open(fsys); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("newer version: want ErrUnsupportedVersion, got %v", err)
	}

	// Version zero is not a valid format.
	zero := append([]byte(nil), raw...)
	zero[len(logMagic)] = 0
	fsys.Replace(logFileName, zero)
	if _, err := Open(fsys); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("version 0: want ErrCorrupt, got %v", err)
	}
}

// TestVersion1Compatibility builds a version-1 log by hand (no clone
// record exists in v1) and proves the current build can read it, then
// upgrades it to v2 on the first clone.
func TestVersion1Compatibility(t *testing.T) {
	fsys := NewMemFS()
	var buf bytes.Buffer
	buf.Write(logMagic)
	buf.WriteByte(logVersion1)

	// v1 create + write + snapshot, encoded with the current wire types
	// (all of which predate v2).
	appendFrame := func(seq uint64, r rec) {
		payload := encodePayload(r)
		body := appendUvar(nil, seq)
		body = append(body, payload...)
		var frame [4]byte
		binary.BigEndian.PutUint32(frame[:], uint32(len(body)+4))
		buf.Write(frame[:])
		buf.Write(body)
		crc := crc32.Checksum(body, crcTable)
		var cb [4]byte
		binary.BigEndian.PutUint32(cb[:], crc)
		buf.Write(cb[:])
	}

	appendFrame(1, rec{typ: recCreate, layer: "v#h1", nblocks: 4})
	appendFrame(2, rec{typ: recWrite, layer: "v#h1", lbn: 0, pbn: 0})
	appendFrame(3, rec{typ: recSnapshot, volume: "v", oldHead: "v#h1", snapName: "s", newHead: "v#h2"})
	fsys.Replace(logFileName, buf.Bytes())

	s, err := Open(fsys)
	if err != nil {
		t.Fatalf("open v1 log: %v", err)
	}
	if s.lg.version != logVersion1 {
		t.Fatalf("version=%d want 1", s.lg.version)
	}
	if p, err := s.resolvedPBN("s", 0); err != nil || p != 0 {
		t.Fatalf("v1 read pbn=%d err=%v", p, err)
	}

	// The first clone upgrades the log to version 2.
	if err := s.Clone("s", "w"); err != nil {
		t.Fatalf("clone on v1 log: %v", err)
	}
	if s.lg.version != logVersion2 {
		t.Fatalf("version after clone=%d want 2", s.lg.version)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: now a v2 log, all state intact.
	s2, err := Open(fsys)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if s2.lg.version != logVersion2 {
		t.Fatalf("persisted version=%d want 2", s2.lg.version)
	}
	if _, ok := s2.volumes["w"]; !ok {
		t.Fatal("cloned volume missing after reopen")
	}
}

func TestVersion1RejectsCloneRecord(t *testing.T) {
	fsys := NewMemFS()
	var buf bytes.Buffer
	buf.Write(logMagic)
	buf.WriteByte(logVersion1)
	body := appendUvar(nil, 1)
	body = append(body, encodePayload(rec{typ: recClone, volume: "w", head: "w#h1", parent: "x#h1", nblocks: 2})...)
	var frame [4]byte
	binary.BigEndian.PutUint32(frame[:], uint32(len(body)+4))
	buf.Write(frame[:])
	buf.Write(body)
	var cb [4]byte
	binary.BigEndian.PutUint32(cb[:], crc32.Checksum(body, crcTable))
	buf.Write(cb[:])
	fsys.Replace(logFileName, buf.Bytes())

	if _, err := Open(fsys); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("v1 log with clone record: want ErrCorrupt, got %v", err)
	}
}

func TestSequenceNumbersMustBeConsecutive(t *testing.T) {
	fsys := NewMemFS()
	var buf bytes.Buffer
	buf.Write(logMagic)
	buf.WriteByte(logVersion2)
	appendFrameRaw := func(seq uint64, r rec) {
		payload := encodePayload(r)
		body := appendUvar(nil, seq)
		body = append(body, payload...)
		var frame [4]byte
		binary.BigEndian.PutUint32(frame[:], uint32(len(body)+4))
		buf.Write(frame[:])
		buf.Write(body)
		var cb [4]byte
		binary.BigEndian.PutUint32(cb[:], crc32.Checksum(body, crcTable))
		buf.Write(cb[:])
	}
	// First record claims sequence 5 instead of 1.
	appendFrameRaw(5, rec{typ: recCreate, layer: "v#h1", nblocks: 4})
	fsys.Replace(logFileName, buf.Bytes())
	if _, err := Open(fsys); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("non-consecutive sequence: want ErrCorrupt, got %v", err)
	}
}

func TestGarbagePayloadIsCorrupt(t *testing.T) {
	fsys := NewMemFS()
	var buf bytes.Buffer
	buf.Write(logMagic)
	buf.WriteByte(logVersion2)
	// Unknown record type.
	body := appendUvar(nil, 1)
	body = append(body, 99)
	var frame [4]byte
	binary.BigEndian.PutUint32(frame[:], uint32(len(body)+4))
	buf.Write(frame[:])
	buf.Write(body)
	var cb [4]byte
	binary.BigEndian.PutUint32(cb[:], crc32.Checksum(body, crcTable))
	buf.Write(cb[:])
	fsys.Replace(logFileName, buf.Bytes())
	if _, err := Open(fsys); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("unknown record type: want ErrCorrupt, got %v", err)
	}
}

func TestLogNeverContainsContent(t *testing.T) {
	_, _, raw := buildPopulatedLog(t)
	for _, secret := range []string{"payload-zero", "payload-one"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("log contains block content %q", secret)
		}
	}
}

func TestFrameLengthSanity(t *testing.T) {
	fsys := NewMemFS()
	var buf bytes.Buffer
	buf.Write(logMagic)
	buf.WriteByte(logVersion2)
	// Frame length smaller than the mandatory 4-byte CRC suffix.
	var frame [4]byte
	binary.BigEndian.PutUint32(frame[:], 2)
	buf.Write(frame[:])
	buf.Write([]byte{0, 0})
	fsys.Replace(logFileName, buf.Bytes())
	if _, err := Open(fsys); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bogus frame length: want ErrCorrupt, got %v", err)
	}
}
