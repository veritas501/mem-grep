package distill

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A lock is judged by its holder's process id only inside the holder's pid namespace: seen from
// a sandbox or a container the same pid names nothing, and the lock must hold all the same.
func TestLockAcrossNamespaces(t *testing.T) {
	old := ownNS
	ownNS = "pid:[777]"
	t.Cleanup(func() { ownNS = old })
	const gone = "2147483646" // no process has this id

	held := func(t *testing.T, content string, age time.Duration) (home string, err error) {
		t.Helper()
		home = t.TempDir()
		for _, name := range []string{"lock", "daemon.lock"} {
			path := filepath.Join(home, name)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			when := time.Now().Add(-age)
			if err := os.Chtimes(path, when, when); err != nil {
				t.Fatal(err)
			}
		}
		l, err := Acquire(home, 0)
		if err == nil {
			l.Release()
		}
		return home, err
	}

	// our own namespace: a holder that is gone frees the lock at once
	home, err := held(t, gone+"\npid:[777]\n", 0)
	if err != nil || DaemonPID(home) != 0 || DaemonElsewhere(home) {
		t.Fatalf("a dead holder in this namespace: %v, daemon %d", err, DaemonPID(home))
	}
	// another namespace: the pid says nothing here, the lock holds
	home, err = held(t, gone+"\npid:[4026531836]\n", 0)
	if !errors.Is(err, ErrLocked) || DaemonPID(home) == 0 || !DaemonElsewhere(home) {
		t.Fatalf("a holder in another namespace: %v, daemon %d", err, DaemonPID(home))
	}
	// a lock written before the namespace was recorded is the machine's own
	home, err = held(t, gone+"\n", 0)
	if !errors.Is(err, ErrLocked) || DaemonPID(home) == 0 {
		t.Fatalf("an old lock seen from inside a namespace: %v, daemon %d", err, DaemonPID(home))
	}
	ownNS = initNS
	if home, err = held(t, gone+"\n", 0); err != nil || DaemonPID(home) != 0 {
		t.Fatalf("an old lock seen from the machine itself: %v, daemon %d", err, DaemonPID(home))
	}
	ownNS = "pid:[777]"
	// whatever the namespace: a lock nobody refreshed for long is taken over
	if home, err = held(t, gone+"\npid:[4026531836]\n", staleAfter+time.Minute); err != nil || DaemonPID(home) != 0 {
		t.Fatalf("a stale lock of another namespace: %v, daemon %d", err, DaemonPID(home))
	}
	// what this process writes names its namespace
	home = t.TempDir()
	l, err := Acquire(home, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if pid, ns := owner(filepath.Join(home, "lock")); pid != os.Getpid() || ns != "pid:[777]" {
		t.Fatalf("lock holds %d %q", pid, ns)
	}
}
