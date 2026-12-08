// Package stacklock keeps serv-kun commands that change a stack from running
// on it at the same time.
//
// The case that makes this necessary rather than tidy: postgres-upgrade stops
// the stack and runs PostgreSQL in a container of its own on the database's
// files. A deploy arriving from CI in the meantime finds the database stopped
// and starts it — a second server on the same data directory, which the lock
// file PostgreSQL keeps there does not stop across containers (both run as
// PID 1, so each takes the other's lock for a stale one of its own).
package stacklock

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Dir holds the lock files. /run is cleared on boot, and a lock does not
// outlive the process holding it anyway: flock(2) is released when the
// process exits, however it exits.
var Dir = "/run/serv-kun"

var poll = 2 * time.Second

// Lock is a held stack lock.
type Lock struct{ f *os.File }

// BusyError is returned when another command still holds the lock once the
// wait is over.
type BusyError struct{ Holder string }

func (e *BusyError) Error() string {
	if e.Holder == "" {
		return "another serv-kun command is changing this stack"
	}
	return "another serv-kun command is changing this stack: " + e.Holder
}

// Path is the lock file for the stack in projectDir.
func Path(projectDir string) string {
	abs, err := filepath.Abs(projectDir)
	if err != nil {
		abs = projectDir
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return filepath.Join(Dir, "stack-"+hex.EncodeToString(sum[:8])+".lock")
}

// Acquire takes the lock for the stack in projectDir on behalf of what (a
// command name), waiting up to wait for the command that holds it. waiting,
// if not nil, is called once, with what the holder said it was, when Acquire
// has to wait.
func Acquire(projectDir, what string, wait time.Duration, waiting func(holder string)) (*Lock, error) {
	if err := os.MkdirAll(Dir, 0o755); err != nil {
		return nil, err
	}
	p := Path(projectDir)
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	announced := false
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", p, err)
		}
		holder := readHolder(p)
		if !time.Now().Before(deadline) {
			f.Close()
			return nil, &BusyError{Holder: holder}
		}
		if !announced && waiting != nil {
			waiting(holder)
			announced = true
		}
		time.Sleep(min(poll, time.Until(deadline)))
	}
	// Say who holds it, for the message a waiting command prints.
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(fmt.Sprintf("%s (pid %d, since %s)\n", what, os.Getpid(), time.Now().Format("15:04:05"))), 0)
	return &Lock{f: f}, nil
}

// Release gives the lock up. It is safe to call on a nil Lock, and twice.
func (l *Lock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = l.f.Truncate(0)
	_ = l.f.Close()
	l.f = nil
}

func readHolder(p string) string {
	data, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
