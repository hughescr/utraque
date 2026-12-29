package obs_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/hughescr/utraque/internal/obs"
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLogFileCreatesPrivateFileAndParent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "utraque.log")
	var fallback bytes.Buffer
	l, err := obs.OpenLogFile(path, &fallback)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Write([]byte("one\n")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", info.Mode().Perm())
	}
	if got := readFile(t, path); got != "one\n" || fallback.Len() != 0 {
		t.Errorf("file = %q, fallback = %q", got, fallback.String())
	}
}

func TestLogFileAppendsToAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "utraque.log")
	if err := os.WriteFile(path, []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := obs.OpenLogFile(path, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = l.Write([]byte("after\n"))
	if got := readFile(t, path); got != "before\nafter\n" {
		t.Errorf("file = %q", got)
	}
}

func TestLogFileTightensTheModeOfAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "utraque.log")
	if err := os.WriteFile(path, []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil { // not subject to the umask
		t.Fatal(err)
	}
	if _, err := obs.OpenLogFile(path, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || readFile(t, path) != "before\n" {
		t.Errorf("mode = %o, content = %q", info.Mode().Perm(), readFile(t, path))
	}
}

// A FIFO without a reader would block a plain open for ever, and a device can be
// opened but is not a log file.
func TestOpenPrivateRefusesWhatIsNotARegularFile(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{fifo, os.DevNull} {
		// Read-write, so that opening the FIFO succeeds and the check decides.
		if f, err := obs.OpenPrivate(path, os.O_RDWR); err == nil {
			_ = f.Close()
			t.Errorf("%s was accepted", path)
		}
	}
	if _, err := obs.OpenLogFile(fifo, &bytes.Buffer{}); err == nil {
		t.Error("a FIFO was accepted as the log file")
	}
}

// The old descriptor is an archive about to be compressed and deleted, so a
// failed reopen must not leave records going there.
func TestLogFileUsesTheFallbackWhenReopenFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "utraque.log")
	var fallback bytes.Buffer
	l, err := obs.OpenLogFile(path, &fallback)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".0"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := l.Reopen(); err == nil {
		t.Fatal("Reopen succeeded on a directory")
	}
	_, _ = l.Write([]byte("kept\n"))
	if got := readFile(t, path+".0"); got != "" || fallback.String() != "kept\n" {
		t.Errorf("old file = %q, fallback = %q", got, fallback.String())
	}
}

func TestLogFileFallsBackUntilAReopenSucceeds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "utraque.log")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	var fallback bytes.Buffer
	l, err := obs.OpenLogFile(path, &fallback)
	if err == nil {
		t.Fatal("OpenLogFile succeeded on a directory")
	}
	if n, err := l.Write([]byte("lost?\n")); n != 6 || err != nil {
		t.Errorf("Write = %d, %v", n, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := l.Reopen(); err != nil {
		t.Fatal(err)
	}
	_, _ = l.Write([]byte("back\n"))
	if fallback.String() != "lost?\n" || readFile(t, path) != "back\n" {
		t.Errorf("fallback = %q, file = %q", fallback.String(), readFile(t, path))
	}
}

// Writers run while the file is renamed and reopened several times: every
// record must arrive exactly once and whole, in one of the files. At least one
// record precedes the first rotation, and each writer's last ones follow the
// last rotation, so both sides of a reopen are known to be in use.
func TestLogFileConcurrentWritesAcrossReopens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "utraque.log")
	const writers, records, rotations, afterwards = 8, 200, 5, 10
	var fallback bytes.Buffer
	l, err := obs.OpenLogFile(path, &fallback)
	if err != nil {
		t.Fatal(err)
	}
	log, err := obs.NewLogger(l, slog.LevelInfo, obs.FormatText)
	if err != nil {
		t.Fatal(err)
	}
	// Each writer reports passing every rotation point, so the renames are
	// spread through the writing instead of all landing before or after it.
	passed := make(chan struct{}, writers*rotations)
	allRotated := make(chan struct{})
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for r := range records {
				if r == records-afterwards {
					<-allRotated
				}
				log.Info("m", slog.String("id", fmt.Sprintf("%d-%d", w, r)))
				if r%(records/rotations) == 0 {
					passed <- struct{}{}
				}
			}
		})
	}
	paths := []string{path}
	for i := range rotations {
		for range writers {
			<-passed
		}
		rotated := fmt.Sprintf("%s.%d", path, i)
		if err := os.Rename(path, rotated); err != nil {
			t.Fatal(err)
		}
		if err := l.Reopen(); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, rotated)
	}
	close(allRotated)
	wg.Wait()
	if fallback.Len() != 0 {
		t.Errorf("fallback used: %s", fallback.String())
	}
	if readFile(t, path+".0") == "" {
		t.Error("no record in the first archive")
	}
	if n := strings.Count(readFile(t, path), "\n"); n < writers*afterwards {
		t.Errorf("%d records after the last rotation, want at least %d", n, writers*afterwards)
	}
	seen := map[string]int{}
	for _, p := range paths {
		for line := range strings.Lines(readFile(t, p)) {
			_, id, ok := strings.Cut(line, " id=")
			if !ok || !strings.HasPrefix(line, "time=") || !strings.HasSuffix(id, "\n") || strings.Contains(id, " ") {
				t.Fatalf("damaged record %q", line)
			}
			seen[id]++
		}
	}
	if len(seen) != writers*records {
		t.Errorf("%d distinct records, want %d", len(seen), writers*records)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("record %q written %d times", id, n)
		}
	}
}
