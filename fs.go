// Package cow implements an in-memory simulated block device with
// copy-on-write volumes and named snapshots. Volume and snapshot metadata is
// persisted in a checksummed write-ahead log; physical block contents exist
// only in memory and are never written to the log.
package cow

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// ErrClosed is returned when an operation is attempted on a closed store.
var ErrClosed = errors.New("cow: store is closed")

// File is the storage primitive required by the log. It is intentionally
// small so that tests can provide in-memory or fault-injecting implementations.
type File interface {
	ReadAt(b []byte, off int64) (int, error)
	WriteAt(b []byte, off int64) (int, error)
	Size() (int64, error)
	Sync() error
	Close() error
}

// FS opens named files. When create is true a missing file is created;
// otherwise opening a missing file fails.
type FS interface {
	OpenFile(name string, create bool) (File, error)
}

// OSFS stores logs on the local filesystem.
type OSFS struct {
	Dir string
}

// OpenFile implements FS.
func (f OSFS) OpenFile(name string, create bool) (File, error) {
	flag := os.O_RDWR
	if create {
		flag |= os.O_CREATE
	}
	o, err := os.OpenFile(filepath.Join(f.Dir, name), flag, 0o600)
	if err != nil {
		return nil, err
	}
	return osFile{o}, nil
}

type osFile struct{ *os.File }

func (f osFile) Size() (int64, error) {
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// MemFS is an in-memory, concurrency-safe FS used for offline tests.
// Files survive across Open/Close calls until the MemFS itself is discarded.
type MemFS struct {
	mu    sync.Mutex
	files map[string]*MemFile
}

// NewMemFS creates an empty in-memory filesystem.
func NewMemFS() *MemFS {
	return &MemFS{files: map[string]*MemFile{}}
}

// OpenFile implements FS.
func (m *MemFS) OpenFile(name string, create bool) (File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[name]
	if !ok {
		if !create {
			return nil, fs.ErrNotExist
		}
		f = &MemFile{name: name}
		m.files[name] = f
	}
	// Reopening a previously closed file must succeed; contents persist.
	f.closed = false
	f.opens++
	return f, nil
}

// Snapshot returns a copy of the raw bytes backing name.
func (m *MemFS) Snapshot(name string) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[name]
	if !ok {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]byte, len(f.data))
	copy(out, f.data)
	return out
}

// Replace overwrites name with data, simulating external corruption or
// an out-of-band truncation.
func (m *MemFS) Replace(name string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[name]
	if !ok {
		f = &MemFile{name: name}
		m.files[name] = f
	}
	f.mu.Lock()
	f.data = append([]byte(nil), data...)
	f.mu.Unlock()
}

// Truncate cuts the file at size, simulating a torn tail.
func (m *MemFS) Truncate(name string, size int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[name]
	if !ok {
		return
	}
	f.mu.Lock()
	if int64(len(f.data)) > size {
		f.data = f.data[:size]
	}
	f.mu.Unlock()
}

// MemFile is a File backed by a growable byte slice.
type MemFile struct {
	mu     sync.Mutex
	name   string
	data   []byte
	closed bool
	opens  int
}

// ReadAt implements File.
func (f *MemFile) ReadAt(b []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, fs.ErrClosed
	}
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(b, f.data[off:])
	if n < len(b) {
		return n, io.EOF
	}
	return n, nil
}

// WriteAt implements File. Writes grow the buffer when needed.
func (f *MemFile) WriteAt(b []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, fs.ErrClosed
	}
	end := off + int64(len(b))
	if end > int64(len(f.data)) {
		grown := make([]byte, end)
		copy(grown, f.data)
		f.data = grown
	}
	copy(f.data[off:end], b)
	return len(b), nil
}

// Size implements File.
func (f *MemFile) Size() (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, fs.ErrClosed
	}
	return int64(len(f.data)), nil
}

// Sync implements File (durable by construction in memory).
func (f *MemFile) Sync() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return fs.ErrClosed
	}
	return nil
}

// Close implements File.
func (f *MemFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return fs.ErrClosed
	}
	f.closed = true
	return nil
}
