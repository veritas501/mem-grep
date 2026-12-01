package distill

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A lock is judged by its holder's process id only inside the holder's pid namespace: seen from
// a sandbox or a container the same pid names nothing, and the lock must hold all the same.
func TestLockAcrossNamespaces(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no pid namespaces, and a holder's process cannot be probed: every holder counts as alive")
	}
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

// A holder whose lock was taken over (it went unrefreshed too long) leaves the new owner's lock
// alone, and of several processes that find a lock abandoned one gets it.
func TestLockTakeover(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "lock")
	first, err := Acquire(home, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(home, 0); !errors.Is(err, ErrLocked) {
		t.Fatalf("a held lock was given out again: %v", err)
	}
	// nobody refreshed it for long: the next one takes it over
	long := time.Now().Add(-staleAfter - time.Minute)
	if err := os.Chtimes(path, long, long); err != nil {
		t.Fatal(err)
	}
	const contenders = 8
	got := make(chan *Lock, contenders)
	for i := 0; i < contenders; i++ {
		go func() {
			l, _ := Acquire(home, 0)
			got <- l
		}()
	}
	var second *Lock
	for i := 0; i < contenders; i++ {
		if l := <-got; l != nil {
			if second != nil {
				t.Fatal("two contenders hold the same lock")
			}
			second = l
		}
	}
	if second == nil {
		t.Fatal("nobody took the abandoned lock over")
	}
	// the first holder finishes at last: it must not touch what is no longer its own
	before, _ := os.Stat(path)
	first.Refresh()
	first.Release()
	after, err := os.Stat(path)
	if err != nil || !after.ModTime().Equal(before.ModTime()) || !second.held() {
		t.Fatalf("the old holder touched the new owner's lock: %v", err)
	}
	if _, err := Acquire(home, 0); !errors.Is(err, ErrLocked) {
		t.Fatalf("the lock was free although its new owner holds it: %v", err)
	}
	second.Release()
	if _, err := os.Stat(path); err == nil {
		t.Fatal("the owner could not release its lock")
	}
	// a gate left by a process that died does not block for ever
	if err := os.WriteFile(path, []byte("2147483646\n"+ownNS+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, long, long); err != nil { // abandoned by its age, on every system
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".takeover", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	_ = os.Chtimes(path+".takeover", old, old)
	l, err := Acquire(home, time.Second)
	if err != nil {
		t.Fatalf("a stale gate blocked the takeover: %v", err)
	}
	l.Release()
}
