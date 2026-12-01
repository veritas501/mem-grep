package distill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mg starts the daemon by itself: once for a home with settings, never for one without, never
// beside a running one, and with an environment that does not carry a redirected search along.
func TestAutostart(t *testing.T) {
	home := filepath.Join(t.TempDir(), "mem-grep")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	var started [][]string
	oldExe, oldStart := executable, start
	executable = func() (string, error) { return "/usr/local/bin/mg", nil }
	start = func(exe, dir string, env []string) error {
		if exe != "/usr/local/bin/mg" || dir != home {
			t.Errorf("started %s in %s", exe, dir)
		}
		started = append(started, env)
		return nil
	}
	t.Cleanup(func() { executable, start = oldExe, oldStart })
	t.Setenv("MG_NO_DAEMON", "")
	os.Unsetenv("MG_NO_DAEMON")
	again := func() { _ = os.Remove(filepath.Join(home, "daemon.try")) }

	Autostart(home)
	if len(started) != 0 {
		t.Fatal("a home without settings got a daemon")
	}
	if err := os.WriteFile(SettingsPath(home), []byte("[distill]\nmodel = \"x/y\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MG_OMP_DIRS", "/somewhere/fixtures")
	t.Setenv("MG_HOME", "some/relative/place") // the daemon gets the home that was looked at, in full
	Autostart(home)
	if len(started) != 1 {
		t.Fatalf("a home with settings: %d daemons started", len(started))
	}
	env := strings.Join(started[0], "\n")
	if strings.Contains(env, "MG_OMP_DIRS") || !strings.Contains(env, "MG_HOME="+home) || !strings.Contains(env, "PATH=") {
		t.Fatalf("the daemon's environment:\n%s", env)
	}
	// a daemon that did not come up is not started again by the next search
	Autostart(home)
	if len(started) != 1 {
		t.Fatal("started again within the minute")
	}
	old := time.Now().Add(-2 * retryAfter)
	if err := os.Chtimes(filepath.Join(home, "daemon.try"), old, old); err != nil {
		t.Fatal(err)
	}
	Autostart(home)
	if len(started) != 2 {
		t.Fatal("not started again after the wait")
	}

	// none beside a running one (this process holds the daemon's lock)
	again()
	guard, err := AcquireDaemon(home)
	if err != nil {
		t.Fatal(err)
	}
	Autostart(home)
	guard.Release()
	if len(started) != 2 {
		t.Fatal("started beside a running daemon")
	}

	// switched off: by the environment, by the settings; and never from a "go run" binary
	t.Setenv("MG_NO_DAEMON", "1")
	Autostart(home)
	os.Unsetenv("MG_NO_DAEMON")
	if err := os.WriteFile(SettingsPath(home), []byte("[daemon]\nautostart = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	Autostart(home)
	// a home that wants no daemon costs the next searches no reading of settings either
	if _, err := os.Stat(filepath.Join(home, "daemon.try")); err != nil {
		t.Fatal("no stamp for a home whose daemon is switched off")
	}
	again()
	if err := os.WriteFile(SettingsPath(home), []byte("[distill]\nmodle = \"typo\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	Autostart(home) // settings that cannot be read start nothing
	again()
	if err := os.WriteFile(SettingsPath(home), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	executable = func() (string, error) { return "/tmp/go-build123/b001/exe/mg", nil }
	Autostart(home)
	if len(started) != 2 {
		t.Fatalf("started although switched off: %d", len(started))
	}
	again()
	executable = func() (string, error) { return "/usr/local/bin/mg", nil }
	Autostart(home)
	if len(started) != 3 {
		t.Fatal("an empty settings file is settings: the daemon should start")
	}
}
