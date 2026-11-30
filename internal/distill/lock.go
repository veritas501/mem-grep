package distill

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

// Acquire takes the lock of a mem-grep home, waiting up to wait for a holder to finish.
func Acquire(home string, wait time.Duration) (*Lock, error) {
	if err := os.MkdirAll(home, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(home, "lock")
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
		if st, serr := os.Stat(path); serr == nil && time.Since(st.ModTime()) > staleAfter {
			_ = os.Remove(path) // the holder is gone; try again at once
			continue
		}
		if time.Now().After(deadline) {
			owner, _ := os.ReadFile(path)
			return nil, fmt.Errorf("%w: %s held by process %s", ErrLocked, path, strings.TrimSpace(string(owner)))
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
