package distill

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A lock file keeps two writers apart (the daemon and a command, or two commands): the ledger
// and a memory are each read, changed and written back. The file holds the owner's process id;
// a lock nobody has refreshed for staleAfter is taken over, so a killed process does not block
// the next one for ever.

const staleAfter = 30 * time.Minute

// ErrLocked means another mgd holds the lock.
var ErrLocked = errors.New("another mgd is writing (the daemon, or a pass in progress)")

// Lock is a held lock.
type Lock struct{ path string }

// Acquire takes the write lock of a mem-grep home, waiting up to wait for a holder to finish.
func Acquire(home string, wait time.Duration) (*Lock, error) { return acquire(home, "lock", wait) }

// AcquireDaemon takes the lock that keeps a home to one daemon. The daemon holds it for as long
// as it runs and refreshes it; it takes the write lock only for the length of a pass.
func AcquireDaemon(home string) (*Lock, error) {
	l, err := acquire(home, "daemon.lock", 0)
	if errors.Is(err, ErrLocked) {
		return nil, fmt.Errorf("a daemon is already running for %s", home)
	}
	return l, err
}

// DaemonPID returns the process id of the running daemon of a home, or 0.
func DaemonPID(home string) int {
	path := filepath.Join(home, "daemon.lock")
	st, err := os.Stat(path)
	if err != nil || time.Since(st.ModTime()) > staleAfter {
		return 0
	}
	if pid := owner(path); alive(pid) {
		return pid
	}
	return 0
}

// owner reads the process id a lock file holds; 0 when it cannot be read (it is being written).
func owner(path string) int {
	data, _ := os.ReadFile(path)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid
}

// alive reports whether a process exists, as far as that can be told: a lock whose holder was
// killed is free at once instead of after staleAfter. Where it cannot be told (Windows, an
// unreadable lock) the holder counts as alive.
func alive(pid int) bool {
	if pid <= 0 || runtime.GOOS == "windows" {
		return true
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

func acquire(home, name string, wait time.Duration) (*Lock, error) {
	if err := os.MkdirAll(home, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(home, name)
	deadline := time.Now().Add(wait)
	for {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
			_ = f.Close()
			return &Lock{path: path}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if st, serr := os.Stat(path); serr == nil && (time.Since(st.ModTime()) > staleAfter || !alive(owner(path))) {
			_ = os.Remove(path) // the holder is gone; try again at once
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: %s held by process %d", ErrLocked, path, owner(path))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Refresh tells waiting processes the holder is alive; a long pass calls it between sessions.
func (l *Lock) Refresh() {
	now := time.Now()
	_ = os.Chtimes(l.path, now, now)
}

// Release gives the lock up.
func (l *Lock) Release() { _ = os.Remove(l.path) }
