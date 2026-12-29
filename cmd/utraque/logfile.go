package main

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/hughescr/utraque/internal/config"
	"github.com/hughescr/utraque/internal/obs"
)

// logSetup is the logger and what goes with it. publishPID and stop are never
// nil.
type logSetup struct {
	log *slog.Logger
	// publishPID writes the pid file that tells a log rotator whom to signal.
	// It is for a process that holds its listeners: an instance that failed to
	// bind must not take the file from the one that is serving.
	publishPID func()
	// stop empties the pid file, if it is still ours, and stops handling the
	// signal.
	stop func()
}

// setupLog builds the logger. With a log file configured it also reopens that
// file on reopenSignal; the handler is in place before publishPID can be called,
// because the signal can kill a process that does not handle it. Trouble with
// the log or pid file is a warning, never a failed start.
//
// With no log file the signal keeps its default action, which for SIGHUP ends
// the process, so no pid file is written to invite it.
func setupLog(cfg config.Config, stderr io.Writer) (logSetup, error) {
	if cfg.Log.File == "" {
		log, err := obs.NewLogger(stderr, cfg.SlogLevel(), cfg.Log.Format)
		if err != nil {
			return logSetup{}, err
		}
		if cfg.Log.PIDFile != "" {
			log.Warn("no pid file written: " + config.EnvPIDFile + " needs " + config.EnvLogFile)
		}
		return logSetup{log: log, publishPID: func() {}, stop: func() {}}, nil
	}

	file, openErr := obs.OpenLogFile(cfg.Log.File, stderr)
	log, err := obs.NewLogger(file, cfg.SlogLevel(), cfg.Log.Format)
	if err != nil {
		return logSetup{}, err
	}
	if openErr != nil {
		log.Warn("cannot open the log file; logging to stderr", slog.String("err", openErr.Error()))
	}
	reopen := func() {
		if err := file.Reopen(); err != nil {
			log.Warn("cannot reopen the log file; logging to stderr until the next signal",
				slog.String("err", err.Error()))
		}
	}
	stopReopening := onReopenSignal(reopen)
	if cfg.Log.PIDFile == "" {
		return logSetup{log: log, publishPID: func() {}, stop: stopReopening}, nil
	}
	published := false
	return logSetup{
		log: log,
		publishPID: func() {
			err := errPIDFileIsLog
			if !sameFile(cfg.Log.PIDFile, cfg.Log.File) {
				err = writePIDFile(cfg.Log.PIDFile)
			}
			if err != nil {
				log.Warn("cannot write the pid file; the log will not be reopened after a rotation",
					slog.String("err", err.Error()))
				return
			}
			published = true
			// A rotation since the log was opened had nobody to signal.
			reopen()
		},
		stop: func() {
			if published {
				clearPIDFile(cfg.Log.PIDFile)
			}
			stopReopening()
		},
	}, nil
}

var errPIDFileIsLog = errors.New("it is the log file under another name")

// sameFile reports whether two paths lead to one existing file. The config check
// compares spellings only, and a link or a case-insensitive file system gives one
// file several; writing the pid would then empty the log.
func sameFile(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// onReopenSignal calls reopen for every reopenSignal until the returned stop is
// called.
func onReopenSignal(reopen func()) (stop func()) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, reopenSignal)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-signals:
				reopen()
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(signals)
		close(done)
	}
}

// openPIDFile opens the pid file and locks it until it is closed, so that one
// process checking and emptying it and another writing it cannot interleave.
func openPIDFile(path string, flag int) (*os.File, error) {
	f, err := obs.OpenPrivate(path, os.O_RDWR|flag)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// writePIDFile records this process's pid in path.
func writePIDFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := openPIDFile(path, os.O_CREATE)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	return err
}

// clearPIDFile empties path if it still holds this process's pid; a newer
// process may have replaced it while this one drained. The file is emptied and
// not deleted because newsyslog leaves the archive uncompressed when the file is
// missing, but compresses it when the file is empty.
func clearPIDFile(path string) {
	f, err := openPIDFile(path, 0)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(f)
	if err != nil || strings.TrimSpace(string(b)) != strconv.Itoa(os.Getpid()) {
		return
	}
	_ = f.Truncate(0)
}
