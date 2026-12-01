package distill

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The daemon needs no service manager: every run of mg looks whether one is running for its
// home and, if not, starts "mg --daemon" detached from the terminal and from mg itself. mg exits
// at once, so the daemon is left to the init process and outlives the shell, the agent and the
// session that happened to run mg. Nothing is started for a home without settings: writing
// $MG_HOME/config.toml is what turns distilling on.

// retryAfter keeps a daemon that cannot start (settings it rejects, a home it cannot write)
// from being started again by every run of mg.
const retryAfter = time.Minute

// Autostart starts the daemon of a home in the background when it has settings, wants one
// (daemon.autostart, on by default) and has none running. It reports nothing and never waits:
// a search must not get slower or fail because of it.
func Autostart(home string) {
	if os.Getenv("MG_NO_DAEMON") != "" {
		return
	}
	if _, err := os.Stat(SettingsPath(home)); err != nil {
		return
	}
	if DaemonPID(home) > 0 {
		return
	}
	stamp := filepath.Join(home, "daemon.try")
	if st, err := os.Stat(stamp); err == nil && time.Since(st.ModTime()) < retryAfter {
		return
	}
	// From here on there is work (the settings are read); the stamp is written first, so that a
	// home whose daemon is switched off or whose settings cannot be read costs the next searches
	// two stats as well, and a change to the settings takes effect within the minute.
	_ = os.WriteFile(stamp, nil, 0o600)
	exe, err := executable()
	if err != nil || strings.Contains(filepath.ToSlash(exe), "/go-build") {
		return // "go run" built it in a temporary place: nothing a daemon should run from
	}
	set, err := LoadSettings(home)
	if err != nil || !set.Daemon.Autostart {
		return // mg mem status reports settings that cannot be read
	}
	// Which sessions the daemon reads must not depend on the shell that happened to start it:
	// a search with the session directories redirected for one command (MG_OMP_DIRS=… mg …)
	// would leave a daemon distilling those for good. Lasting redirections go into $MG_HOME/env.
	// The home is handed on as the full path of the one looked at here: the daemon runs in
	// another directory, where a relative MG_HOME would name another place.
	if abs, err := filepath.Abs(home); err == nil {
		home = abs
	}
	env := []string{"MG_HOME=" + home}
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); !strings.HasPrefix(name, "MG_") {
			env = append(env, kv)
		}
	}
	_ = start(exe, home, env)
}

// executable and start are variables so that a test can stand in for them.
var (
	executable = os.Executable
	start      = func(exe, home string, env []string) error {
		cmd := exec.Command(exe, "--daemon")
		cmd.Dir = home // not a project, and a directory that stays
		cmd.Env = env
		detach(cmd)
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
)
