package mem

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/veritas501/mem-grep/internal/distill"
)

// The daemon is a loop of passes. It holds daemon.lock for as long as it runs (one daemon per
// home) and the write lock only during a pass, so the other commands keep working. What it does
// goes to $MG_HOME/daemon.log; what mg mem status needs goes to state.json.

const logLimit = 1 << 20 // daemon.log is rotated to daemon.log.1 beyond this

// logger appends timestamped lines to the daemon's log.
type logger struct{ path string }

func (l logger) printf(format string, args ...any) {
	if st, err := os.Stat(l.path); err == nil && st.Size() > logLimit {
		_ = os.Rename(l.path, l.path+".1")
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s  %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}

// pass runs one pass for the daemon: within the hour's budget of distiller calls, under the
// write lock, with its outcome recorded.
func (a *app) daemonPass(ctx context.Context, log logger) {
	set, err := distill.LoadSettings(a.store.Home)
	if err != nil {
		log.printf("settings: %v", err)
		return
	}
	now := a.now()
	state := distill.LoadState(a.store.Home)
	budget := set.Distill.MaxCallsPerHour - state.CallsSince(now.Add(-time.Hour))
	if set.Distill.MaxCallsPerHour > 0 && budget <= 0 {
		return // the hour's calls are used up; the work waits
	}
	files, err := a.files()
	if err != nil {
		log.printf("sessions: %v", err)
		return
	}
	lock, err := distill.Acquire(a.store.Home, 0)
	if err != nil {
		return // a command is writing; the next pass will do
	}
	defer lock.Release()
	// What a command recorded while the sessions were being found (a foreground pass and its
	// calls) must be counted and must not be written over: the state is read under the lock.
	state = distill.LoadState(a.store.Home)
	if budget = set.Distill.MaxCallsPerHour - state.CallsSince(now.Add(-time.Hour)); set.Distill.MaxCallsPerHour > 0 && budget <= 0 {
		return
	}
	opt := distill.PassOptions{Options: distill.Options{Idle: time.Duration(set.Distill.Idle), Now: now}, Distill: a.distiller(set),
		Decide: distill.HTTPDecider(set.Decide), Fast: distill.FastDecider(set.Decide), Logf: log.printf, Tick: lock.Refresh}
	if set.Distill.MaxCallsPerHour > 0 {
		opt.MaxCalls = budget
	}
	rep, err := distill.Pass(ctx, files, a.store, set, opt)
	if errors.Is(err, context.Canceled) {
		err = nil
	}
	if err != nil {
		log.printf("pass failed: %v", err)
	}
	if rep.Calls > 0 || rep.Decisions > 0 || rep.Skipped > 0 || err != nil {
		log.printf("pass: %d sessions, %d without a signal, %d distiller calls, %d decisions, %d memories written, %d dropped, %d failed%s",
			rep.Sessions, rep.Quiet, rep.Calls, rep.Decisions, rep.Added, rep.Dropped, rep.Failed, waited(rep))
	}
	state.Record(rep, err, a.now())
	if err := state.Save(); err != nil {
		log.printf("state: %v", err)
	}
}

func daemonCmd(a *app) *cobra.Command {
	var interval time.Duration
	var passes int
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Stay in the background and run a pass every few minutes",
		Long: `Run passes for as long as the process lives: every distill.interval (default 5m) it looks for
sessions that are over and distils them, within distill.max_calls_per_hour (60) distiller calls. It
writes what it does to $MG_HOME/daemon.log; mg mem status shows where it stands. One daemon per home.

mg starts this by itself (docs/mem-distill.md, The daemon); mg --daemon is the same command.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			set, err := distill.LoadSettings(a.store.Home)
			if err != nil {
				return err
			}
			if !cmd.Flags().Changed("interval") {
				interval = time.Duration(set.Distill.Interval)
			}
			if interval <= 0 {
				return errors.New("the interval must be positive")
			}
			guard, err := distill.AcquireDaemon(a.store.Home)
			if err != nil {
				return err
			}
			defer guard.Release()
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			log := logger{path: filepath.Join(a.store.Home, "daemon.log")}
			log.printf("daemon started (pid %d, a pass every %s)", os.Getpid(), interval)
			a.printf("-- daemon running; log: %s\n", log.path)
			// The guard is kept fresh from the side: a pass can take longer than the half hour
			// after which a lock nobody refreshed counts as abandoned, and a daemon whose guard
			// looked abandoned would get a second daemon beside it.
			go func() {
				alive := time.NewTicker(time.Minute)
				defer alive.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-alive.C:
						guard.Refresh()
					}
				}
			}()
			next := time.NewTimer(0)
			defer next.Stop()
			for n := 0; ; {
				select {
				case <-ctx.Done():
					log.printf("daemon stopped")
					return nil
				case <-next.C:
					a.daemonPass(ctx, log)
					if n++; passes > 0 && n >= passes {
						log.printf("daemon stopped")
						return nil
					}
					next.Reset(interval)
				}
			}
		},
	}
	cmd.Flags().DurationVar(&interval, "interval", 0, "time between passes (default: distill.interval of the settings, 5m)")
	cmd.Flags().IntVar(&passes, "passes", 0, "stop after N passes (0 = run until stopped)")
	_ = cmd.Flags().MarkHidden("passes")
	return cmd
}

func statusCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Where the distilling stands: the daemon, the last pass, the work waiting, the memories",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			set, err := distill.LoadSettings(a.store.Home)
			if err != nil {
				return err
			}
			now := a.now()
			if pid := distill.DaemonPID(a.store.Home); pid > 0 && distill.DaemonElsewhere(a.store.Home) {
				a.printf("daemon     running, in another pid namespace than this shell (a sandbox or a container, or the machine itself seen from one): pid %d there\n", pid)
			} else if pid > 0 {
				a.printf("daemon     running (pid %d)\n", pid)
			} else {
				a.printf("daemon     not running (the next run of mg starts it; mg --daemon runs it in the foreground)\n")
			}
			state := distill.LoadState(a.store.Home)
			if state.LastPass == "" {
				a.printf("last pass  none yet\n")
			} else {
				a.printf("last pass  %s: %s, %s, %s written, %d dropped, %d failed\n", shortTime(state.LastPass), plural(state.Last.Sessions, "session"),
					plural(state.Last.Calls, "distiller call"), plural(state.Last.Added, "memory"), state.Last.Dropped, state.Last.Failed)
				if state.LastError != "" {
					a.printf("           error: %s\n", state.LastError)
				}
			}
			a.printf("calls      %d in the last hour (limit %d)\n", state.CallsSince(now.Add(-time.Hour)), set.Distill.MaxCallsPerHour)

			switch d := set.Decide; {
			case !d.Configured():
				a.printf("decide     not configured: nothing is verified, duplicates are not found ([decide] in config.toml)\n")
			case d.APIKey == "" && d.APIKeyEnv != "" && os.Getenv(d.APIKeyEnv) == "":
				a.printf("decide     %s, but $%s is not set: put it into %s\n", d.URL, d.APIKeyEnv, filepath.Join(a.store.Home, "env"))
			default:
				a.printf("decide     %s (counts from: verdict %.2f, same %.2f, scope %.2f)\n", d.URL, d.Threshold, d.SameThreshold, d.ScopeThreshold)
				if v := d.ForFast(); d.Fast != nil {
					a.printf("           fast model %s: verdicts on memories (count from %.2f), shortlist of duplicates\n", v.URL, v.Threshold)
				}
			}

			l, err := distill.LoadLedger(a.store.Home)
			if err != nil {
				return err
			}
			files, err := a.files()
			if err != nil {
				return err
			}
			if l.Started == "" {
				a.printf("pending    no pass has run yet: the first one marks the existing history read (mg mem run --backfill 7d reaches back)\n")
			} else {
				ps := distill.FindPending(files, l, distill.Options{Idle: time.Duration(set.Distill.Idle), Now: now})
				turns := 0
				for _, p := range ps {
					turns += len(p.Turns) - p.Done
				}
				a.printf("pending    %s, %s\n", plural(len(ps), "session"), plural(turns, "unread turn"))
			}
			gaveUp := 0
			for _, m := range l.Sessions {
				if m.Fails >= distill.MaxFails {
					gaveUp++
				}
			}
			if gaveUp > 0 {
				a.printf("failures   %s given up after %d failed attempts (see ledger.json)\n", plural(gaveUp, "session"), distill.MaxFails)
			}

			ms, err := distill.List(a.store.MemoryDir())
			if err != nil {
				return err
			}
			probation, expired, soon := 0, 0, 0
			for _, m := range ms {
				switch {
				case !m.Unreviewed():
				case m.Expired(now):
					expired++
				default:
					probation++
					if m.Expired(now.Add(7 * 24 * time.Hour)) {
						soon++
					}
				}
			}
			a.printf("memories   %d: %d on probation (%d expire within a week), %d expired\n", len(ms), probation, soon, expired)
			a.printf("-- settings: %s; log: %s\n", distill.SettingsPath(a.store.Home), filepath.Join(a.store.Home, "daemon.log"))
			return nil
		},
	}
}
