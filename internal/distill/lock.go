package distill

import (
	"crypto/rand"
	"encoding/hex"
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

// ErrLocked means another mg holds the lock.
var ErrLocked = errors.New("another mg is writing (the daemon, or a pass in progress)")

// Lock is a held lock. token is what this process wrote into the file: a holder whose lock was
// taken over (it went unrefreshed for staleAfter) must not refresh or remove the new owner's.
type Lock struct{ path, token string }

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
	if pid, ns := owner(path); alive(pid, ns) {
		return pid
	}
	return 0
}

// DaemonElsewhere reports whether the daemon lock of a home was taken in another pid namespace
// than this process is in (a sandbox, a container, or the machine itself seen from inside one):
// its process id then names nothing here, and it cannot be signalled from here.
func DaemonElsewhere(home string) bool {
	_, ns := owner(filepath.Join(home, "daemon.lock"))
	return ns != ownNS
}

// A lock file holds two lines: the owner's process id and the pid namespace it is a pid of
// ("pid:[4026531836]"; empty where there are no namespaces). A process id means something only
// inside its namespace: an agent's sandbox or a container sees the same home through its own
// process table, where the holder's pid is free or belongs to something else. Judged by pid
// alone, a daemon started in there would take a lock that is very much held.

// initNS is the pid namespace of a Linux machine itself (the kernel's PROC_PID_INIT_INO): what a
// lock written without a namespace line is taken to be in.
const initNS = "pid:[4026531836]"

// ownNS is the pid namespace of this process, "" where it cannot be told (not Linux).
var ownNS = func() string {
	ns, _ := os.Readlink("/proc/self/ns/pid")
	return ns
}()

// owner reads the process id a lock file holds and its namespace; 0 when it cannot be read (it
// is being written).
func owner(path string) (pid int, ns string) {
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	pid, _ = strconv.Atoi(strings.TrimSpace(lines[0]))
	if len(lines) > 1 {
		ns = strings.TrimSpace(lines[1])
	} else if ownNS != "" {
		ns = initNS
	}
	return pid, ns
}

// alive reports whether the holder of a lock exists, as far as that can be told: a lock whose
// holder was killed is free at once instead of after staleAfter. Where it cannot be told
// (Windows, an unreadable lock, a holder in another pid namespace) the holder counts as alive,
// and only a lock nobody refreshed for staleAfter is taken over.
func alive(pid int, ns string) bool {
	if pid <= 0 || runtime.GOOS == "windows" || ns != ownNS {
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
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	// pid, namespace, and a third line that makes this holding unlike any other of the same pid
	token := strconv.Itoa(os.Getpid()) + "\n" + ownNS + "\n" + hex.EncodeToString(nonce[:]) + "\n"
	deadline := time.Now().Add(wait)
	for {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, _ = f.WriteString(token)
			_ = f.Close()
			return &Lock{path: path, token: token}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if abandoned(path) && takeOver(path, token) {
			return &Lock{path: path, token: token}, nil
		}
		if time.Now().After(deadline) {
			pid, _ := owner(path)
			return nil, fmt.Errorf("%w: %s held by process %d", ErrLocked, path, pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// abandoned reports whether a lock file may be taken over: nobody refreshed it for staleAfter,
// or its holder is known to be gone.
func abandoned(path string) bool {
	st, err := os.Stat(path)
	return err == nil && (time.Since(st.ModTime()) > staleAfter || !alive(owner(path)))
}

// takeOver replaces an abandoned lock by one that holds token, in one step: the new file is
// renamed over the old one, so there is no moment without a lock, and of several processes that
// found the same lock abandoned only one gets it. A gate file, held for the length of the check
// and the rename, keeps them apart; a gate left behind by a process that died is ignored after
// ten seconds.
func takeOver(path, token string) bool {
	gate := path + ".takeover"
	f, err := os.OpenFile(gate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if st, serr := os.Stat(gate); serr == nil && time.Since(st.ModTime()) > 10*time.Second {
			_ = os.Remove(gate)
		}
		return false
	}
	_ = f.Close()
	defer func() { _ = os.Remove(gate) }()
	if !abandoned(path) {
		return false // another process took it over, or the holder came back
	}
	fresh := path + ".new"
	if err := os.WriteFile(fresh, []byte(token), 0o600); err != nil {
		return false
	}
	if err := os.Rename(fresh, path); err != nil {
		_ = os.Remove(fresh)
		return false
	}
	return true
}

// held reports whether the lock file is still the one this process wrote.
func (l *Lock) held() bool {
	data, err := os.ReadFile(l.path)
	return err == nil && string(data) == l.token
}

// Refresh tells waiting processes the holder is alive; a long pass calls it before every call
// to a model.
func (l *Lock) Refresh() {
	if l.held() {
		now := time.Now()
		_ = os.Chtimes(l.path, now, now)
	}
}

// Release gives the lock up. A lock that was taken over meanwhile is the new owner's: it stays.
func (l *Lock) Release() {
	if l.held() {
		_ = os.Remove(l.path)
	}
}
