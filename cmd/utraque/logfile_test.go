package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/hughescr/utraque/internal/config"
	"github.com/hughescr/utraque/internal/launchd"
)

// startWithLogEnv runs startup and returns stderr. The listen stub logs one
// record. With onClose nil it then fails, like a port that is in use. Otherwise
// it supplies a loopback listener and startup fails at the next step, the Codex
// version probe; onClose runs when startup closes that listener on its way out.
func startWithLogEnv(t *testing.T, env map[string]string, onClose func()) string {
	t.Helper()
	previousLog := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previousLog) })
	env["HOME"] = t.TempDir()
	env[config.EnvCodexExecutable] = filepath.Join(env["HOME"], "no-such-codex")
	inUse := errors.New("address already in use")
	var stderr bytes.Buffer
	err := runWithListen(t.Context(), func(k string) string { return env[k] }, &stderr,
		func(o launchd.Options) ([]net.Listener, launchd.Source, error) {
			o.Logger.Info("probe record")
			if onClose == nil {
				return nil, launchd.SourceListen, inUse
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			return []net.Listener{closeHook{ln, onClose}}, launchd.SourceListen, nil
		})
	if err == nil || errors.Is(err, inUse) != (onClose == nil) {
		t.Fatalf("runWithListen = %v", err)
	}
	return stderr.String()
}

type closeHook struct {
	net.Listener
	onClose func()
}

func (l closeHook) Close() error { l.onClose(); return l.Listener.Close() }

func fileText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func ownPID() string { return strconv.Itoa(os.Getpid()) + "\n" }

func TestLogFileUnsetLogsToStderrAndWritesNoPIDFile(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "utraque.pid")
	got := startWithLogEnv(t, map[string]string{config.EnvPIDFile: pidFile}, func() {})
	if !strings.Contains(got, "probe record") || !strings.Contains(got, config.EnvPIDFile) {
		t.Errorf("stderr = %q, want the record and a warning about the pid file", got)
	}
	if _, err := os.Stat(pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pid file written although the reopen signal is not handled: %v", err)
	}
}

func TestLogFileReceivesTheLogInsteadOfStderr(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "utraque.log")
	if got := startWithLogEnv(t, map[string]string{config.EnvLogFile: path}, func() {}); got != "" {
		t.Errorf("stderr = %q, want nothing", got)
	}
	if got := fileText(t, path); !strings.Contains(got, "probe record") {
		t.Errorf("log file = %q", got)
	}
}

// Neither file can be opened (both paths are directories): one warning each,
// and startup carries on.
func TestUnusableLogAndPIDFilesOnlyWarn(t *testing.T) {
	got := startWithLogEnv(t, map[string]string{config.EnvLogFile: t.TempDir(), config.EnvPIDFile: t.TempDir()}, func() {})
	if strings.Count(got, `"level":"WARN"`) != 2 || strings.Count(got, "cannot open the log file") != 1 ||
		strings.Count(got, "cannot write the pid file") != 1 || !strings.Contains(got, "probe record") {
		t.Errorf("stderr = %q", got)
	}
}

func TestPIDFileIsWrittenOnceListeningThenEmptiedOnExit(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "utraque.pid")
	var running string
	startWithLogEnv(t, map[string]string{config.EnvLogFile: filepath.Join(dir, "utraque.log"), config.EnvPIDFile: pidFile},
		func() { running = fileText(t, pidFile) })
	if running != ownPID() {
		t.Errorf("pid file while holding the listener = %q, want %q", running, ownPID())
	}
	if got := fileText(t, pidFile); got != "" {
		t.Errorf("pid file after exit = %q, want it present and empty", got)
	}
}

// A pid file that is a link to the log must not empty it, at startup or on exit.
func TestPIDFileLinkedToTheLogIsRefused(t *testing.T) {
	dir := t.TempDir()
	logFile, pidFile := filepath.Join(dir, "utraque.log"), filepath.Join(dir, "utraque.pid")
	if err := os.WriteFile(logFile, []byte("earlier record\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(logFile, pidFile); err != nil {
		t.Fatal(err)
	}
	startWithLogEnv(t, map[string]string{config.EnvLogFile: logFile, config.EnvPIDFile: pidFile}, func() {})
	got := fileText(t, logFile)
	if !strings.HasPrefix(got, "earlier record\n") || !strings.Contains(got, "cannot write the pid file") {
		t.Errorf("log file = %q, want the earlier record kept and a warning", got)
	}
}

// A second instance that cannot bind must leave the serving one's pid alone,
// and so not touch the file at all: here that shows in its mode.
func TestFailedBindLeavesThePIDFileAlone(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "utraque.pid")
	serving := strconv.Itoa(os.Getpid()) + "0\n"
	if err := os.WriteFile(pidFile, []byte(serving), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(pidFile, 0o640); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if info, err := os.Stat(pidFile); err != nil || info.Mode().Perm() != 0o640 {
			t.Errorf("pid file was touched: %v, %v", info, err)
		}
	})
	startWithLogEnv(t, map[string]string{config.EnvLogFile: filepath.Join(dir, "utraque.log"), config.EnvPIDFile: pidFile}, nil)
	if got := fileText(t, pidFile); got != serving {
		t.Errorf("pid file = %q, want %q", got, serving)
	}
}

func TestPIDFileOfANewerProcessIsLeftAlone(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "utraque.pid")
	// Our own pid with a digit added: another process, and a prefix match.
	other := strconv.Itoa(os.Getpid()) + "0\n"
	if err := os.WriteFile(pidFile, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	clearPIDFile(pidFile)
	if got := fileText(t, pidFile); got != other {
		t.Errorf("pid file = %q, want %q untouched", got, other)
	}
}

func TestPIDFileReplacesLongerContentAndTightensTheMode(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "utraque.pid")
	if err := os.WriteFile(pidFile, []byte("a much longer stale line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(pidFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writePIDFile(pidFile); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := fileText(t, pidFile); got != ownPID() || info.Mode().Perm() != 0o600 {
		t.Errorf("content = %q, mode = %o", got, info.Mode().Perm())
	}
}

// While a new process holds the file to write its pid, an exiting one must not
// act on the old content. Without the lock it sometimes empties the file within
// these rounds while the other holds it.
func TestClearingThePIDFileWaitsForAWriter(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "utraque.pid")
	newer := strconv.Itoa(os.Getpid()) + "0\n"
	for range 200 {
		if err := writePIDFile(pidFile); err != nil {
			t.Fatal(err)
		}
		f, err := openPIDFile(pidFile, 0)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { clearPIDFile(pidFile); close(done) }()
		for range 20 { // many chances for an unlocked clear to get in
			if got := fileText(t, pidFile); got != ownPID() {
				t.Fatalf("pid file = %q while another process held it", got)
			}
		}
		if err := f.Truncate(0); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(newer); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		<-done
		if got := fileText(t, pidFile); got != newer {
			t.Fatalf("pid file = %q, want the newer process's", got)
		}
	}
}

// setupLogIn configures a log and a pid file in a new directory.
func setupLogIn(t *testing.T, stderr io.Writer) (s logSetup, logFile string) {
	t.Helper()
	cfg := config.Default()
	dir := t.TempDir()
	cfg.Log.File, cfg.Log.PIDFile = filepath.Join(dir, "utraque.log"), filepath.Join(dir, "utraque.pid")
	s, err := setupLog(cfg, stderr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stop)
	return s, cfg.Log.File
}

func TestPublishingThePIDCatchesAnEarlierRotation(t *testing.T) {
	s, path := setupLogIn(t, io.Discard)
	s.log.Info("first")
	if err := os.Rename(path, path+".0"); err != nil {
		t.Fatal(err)
	}
	s.publishPID()
	s.log.Info("second")
	old, current := fileText(t, path+".0"), fileText(t, path)
	if !strings.Contains(old, "first") || strings.Contains(old, "second") ||
		!strings.Contains(current, "second") || strings.Contains(current, "first") {
		t.Errorf("rotated = %q, current = %q", old, current)
	}
}

func sendReopenSignal(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), reopenSignal); err != nil {
		t.Fatal(err)
	}
}

func TestReopenSignalCallsReopenEveryTime(t *testing.T) {
	reopened := make(chan struct{})
	stop := onReopenSignal(func() { reopened <- struct{}{} })
	defer stop()
	for range 3 {
		sendReopenSignal(t)
		<-reopened
	}
}

// signalWriter hands each record to a channel, so a test can wait for one.
type signalWriter chan string

func (w signalWriter) Write(p []byte) (int, error) { w <- string(p); return len(p), nil }

// The whole path from the signal to a reopen that fails, because the log's path
// is a directory: every signal tries again and warns on stderr, nothing goes to
// the archive, and the log moves to the new file once the path is usable.
func TestFailedReopenWarnsOnStderrAndLaterRecovers(t *testing.T) {
	stderr := make(signalWriter)
	s, path := setupLogIn(t, stderr)
	if err := os.Rename(path, path+".0"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		sendReopenSignal(t)
		if got := <-stderr; !strings.Contains(got, `"level":"WARN"`) || !strings.Contains(got, "cannot reopen the log file") {
			t.Errorf("stderr = %q", got)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// Publishing the pid reopens the log too, and unlike the signal it is
	// finished when it returns.
	s.publishPID()
	s.log.Info("recovered")
	if got := fileText(t, path); !strings.Contains(got, "recovered") {
		t.Errorf("log file = %q", got)
	}
	if got := fileText(t, path+".0"); got != "" {
		t.Errorf("records went to the archive: %q", got)
	}
}
