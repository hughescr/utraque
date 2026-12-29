package obs

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

var errNotRegular = errors.New("not a regular file")

// OpenPrivate opens path with flag and makes sure that it is a regular file only
// its owner can read, tightening the mode of a file that already exists. It
// changes nothing in a file it refuses, so flag must not contain O_TRUNC.
func OpenPrivate(path string, flag int) (*os.File, error) {
	// O_NONBLOCK keeps the open itself from hanging on a FIFO nobody reads; it
	// has no effect on a regular file.
	f, err := os.OpenFile(path, flag|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &os.PathError{Op: "open", Path: path, Err: errNotRegular}
	}
	if err == nil && info.Mode().Perm() != 0o600 {
		err = f.Chmod(0o600)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// LogFile is a log destination that stays open and can be reopened by path, so
// that an external rotator (newsyslog, logrotate) can rename the file and then
// ask for a new one. It never rotates anything itself.
//
// Writes and Reopen take one lock, so a record goes whole to the old file or
// whole to the new one, and never to a closed descriptor. A record the file will
// not take goes to fallback, and only a failure there is returned.
type LogFile struct {
	path     string
	fallback io.Writer

	mu sync.Mutex
	f  *os.File // nil while the path cannot be opened
}

// OpenLogFile opens path for appending, creating it (mode 0600) and its parent
// directory if absent. The LogFile is usable even when err is non-nil: records
// go to fallback until a Reopen succeeds.
func OpenLogFile(path string, fallback io.Writer) (*LogFile, error) {
	l := &LogFile{path: path, fallback: fallback}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return l, err
	}
	return l, l.Reopen()
}

// Write implements io.Writer.
func (l *LogFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		if _, err := l.f.Write(p); err == nil {
			return len(p), nil
		}
	}
	return l.fallback.Write(p)
}

// Reopen opens the path again and switches to it. On failure records go to
// fallback until a later Reopen succeeds. The old descriptor is given up either
// way: after a rotation it is an archive that is about to be compressed and
// deleted, and records written to it would be lost.
func (l *LogFile) Reopen() error {
	// The lock covers the open as well as the swap. Otherwise, of two calls at
	// once, the one that opened the path before a rename could swap last.
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := OpenPrivate(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY)
	if l.f != nil {
		_ = l.f.Close()
	}
	l.f = f
	return err
}
