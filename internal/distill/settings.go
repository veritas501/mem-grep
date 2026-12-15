package distill

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Settings are those of distilling: $MG_HOME/config.toml. A search has none and never reads
// this file; mg only looks whether it exists, to start the daemon (autostart.go).
//
//	[distill]
//	model = "provider/model-id"      # the model the distiller's pi runs
//	pi = "/full/path/to/pi"          # when pi is not on the PATH of whatever runs mg
//	# command = ["my-distiller"]     # instead of pi: reads the prompt on stdin, prints the answer
//	idle = "10m"                     # a session is over when nothing was written for this long
//	interval = "5m"                  # how often the daemon looks
//	max_calls_per_hour = 60
//	ttl = "720h"                     # how long a memory no user line backs stays live unreviewed
//	verify = "log"                   # check later sessions against such memories: off, log, on
//
//	[daemon]
//	autostart = true                 # mg starts the daemon when none is running
//
//	[decide]                         # optional: the decision model (decide.go)
//	url = "http://host:8030/v1/systemone"
//	api_key_env = "MLX_API_KEY"      # or api_key = "…" (keep the file private)
//	# model = "pplx-decider-v1.3"    # sent along when the server serves several
//	threshold = 0.9                  # the probability from which a verdict on a memory counts
//	same_threshold = 0.9             # … from which two memories say the same
//	scope_threshold = 0.7            # … from which a fact holds on the whole machine
//	timeout = "5m"                   # how long one request may take before it is tried again
//
//	[decide.fast]                    # optional: a second, faster model. It gives the verdicts
//	url = "http://host:8060/v1/systemone"   # on memories and shortlists the store for [decide]
//	threshold = 0.85                 # for its verdicts: a smaller model is less sure when right
//	same_floor = 0.1                 # no memory it gives this much says the same: [decide] is not asked
//	# model, api_key, api_key_env, timeout: those of [decide] unless given here
type Settings struct {
	Distill DistillSettings `toml:"distill"`
	Daemon  DaemonSettings  `toml:"daemon"`
	Decide  Endpoint        `toml:"decide"`
}

// DaemonSettings say how the daemon comes to run.
type DaemonSettings struct {
	// Autostart lets every run of mg start the daemon when none is running (autostart.go).
	Autostart bool `toml:"autostart"`
}

// DistillSettings say how a pass runs.
type DistillSettings struct {
	Model string `toml:"model"`
	// Pi is the pi executable, "pi" by default. A daemon started by mg has the PATH of whatever
	// ran mg; with a full path here pi is found from anywhere, and its directory is put on the
	// PATH of the distiller so that the node beside it is found too.
	Pi              string   `toml:"pi"`
	Command         []string `toml:"command"`
	Idle            Duration `toml:"idle"`
	Interval        Duration `toml:"interval"`
	MaxCallsPerHour int      `toml:"max_calls_per_hour"`
	TTL             Duration `toml:"ttl"`
	// MaxChars bounds what one call shows the distiller.
	MaxChars int `toml:"max_chars"`
	// Verify is whether later sessions are checked against the memories on probation: "off",
	// "log" (judge and report, change nothing) or "on" (verify.go).
	Verify string `toml:"verify"`
}

// Endpoint is a model served over HTTP.
type Endpoint struct {
	URL       string `toml:"url"`
	Model     string `toml:"model"`
	APIKey    string `toml:"api_key"`
	APIKeyEnv string `toml:"api_key_env"`
	// Threshold is the probability from which a verdict on a memory on probation counts. The
	// default, 0.9, comes from pplx-decider-v1.3 on a small hand-made set: its right verdicts
	// scored 0.81 to 0.998, its wrong one 0.55.
	Threshold float64 `toml:"threshold"`
	// SameThreshold is the probability from which a new memory says what a known one says. On
	// real memories the same model gave the memory that did say the same 0.99 and more, and the
	// nearest one that did not 0.31 at most.
	SameThreshold float64 `toml:"same_threshold"`
	// ScopeThreshold is the probability from which a fact learnt outside any repository holds
	// on the whole machine. Real cases: a habit of the user scored 0.75, facts about the network
	// and the system 0.97 and more, the path of one tool's directory 0.50.
	ScopeThreshold float64 `toml:"scope_threshold"`
	// Timeout is how long one request may take; a request is tried three times. The longest
	// question a pass asks (forty memories to choose from) took a 27B model on an M4 about half a
	// minute, about a minute with another model busy beside it.
	Timeout Duration `toml:"timeout"`
	// Fast is a second, faster model. A pass asks most of its questions about lines that touch
	// memories on probation (verify.go), and reads the whole store for every new memory to find
	// one that says the same: the fast model gives those verdicts, which only move leases, and
	// shortlists the store for the model above, which still decides on duplicates and scope.
	Fast *FastEndpoint `toml:"fast"`
}

// FastEndpoint is the fast model: what is left empty is that of [decide]. Threshold is the
// probability from which its verdict on a memory counts.
type FastEndpoint struct {
	URL       string   `toml:"url"`
	Model     string   `toml:"model"`
	APIKey    string   `toml:"api_key"`
	APIKeyEnv string   `toml:"api_key_env"`
	Threshold float64  `toml:"threshold"`
	Timeout   Duration `toml:"timeout"`
	// SameFloor: when the fast model gives no memory of the store this probability of saying
	// what a new one says, none does, and the decision model is not asked. See Floor.
	SameFloor *float64 `toml:"same_floor"`
}

// Floor is same_floor, 0.1 unless the settings say otherwise; 0 always asks the decision model.
// Forty real memories, each looked for by its body alone in the store with and without itself:
// pplx-decider-flash-v1.3 gave the memory that said the same 0.61 at least (0.98 and more for 32),
// always more than any other, and the best of the others less than 0.1 for 25. A body is easier
// to match to its own description than a real restatement, hence a floor well below 0.61.
func (e Endpoint) Floor() float64 {
	if e.Fast == nil {
		return 0
	}
	if e.Fast.SameFloor == nil {
		return 0.1
	}
	return *e.Fast.SameFloor
}

// ForFast is the endpoint of the fast model: this one, with what [decide.fast] says instead.
func (e Endpoint) ForFast() Endpoint {
	v := e.Fast
	e.Fast = nil
	if v == nil {
		return e
	}
	if v.URL != "" {
		// another server: the model name of the first means nothing to it
		e.URL, e.Model = v.URL, v.Model
	} else if v.Model != "" {
		e.Model = v.Model
	}
	if v.APIKey != "" || v.APIKeyEnv != "" {
		e.APIKey, e.APIKeyEnv = v.APIKey, v.APIKeyEnv
	}
	if v.Threshold != 0 {
		e.Threshold = v.Threshold
	}
	if v.Timeout != 0 {
		e.Timeout = v.Timeout
	}
	return e
}

// Configured reports whether the endpoint can be called.
func (e Endpoint) Configured() bool { return e.URL != "" }

// Key returns the bearer key: api_key, else the variable api_key_env names.
func (e Endpoint) Key() string {
	if e.APIKey != "" {
		return e.APIKey
	}
	if e.APIKeyEnv != "" {
		return os.Getenv(e.APIKeyEnv)
	}
	return ""
}

// LoadEnv reads $MG_HOME/env, lines of NAME=value, into the environment of this process: the keys
// the settings name (api_key_env) and the distiller's models need. A daemon started by systemd or
// cron has no shell profile to get them from. A variable that is already set keeps its value; a
// missing file is not an error. Keep the file private (chmod 600).
func LoadEnv(home string) error {
	path := filepath.Join(home, "env")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" || strings.ContainsAny(name, " \t") {
			return fmt.Errorf("%s:%d: want NAME=value", path, i+1)
		}
		value = strings.TrimSpace(value)
		if n := len(value); n >= 2 && (value[0] == '"' || value[0] == '\'') && value[n-1] == value[0] {
			value = value[1 : n-1]
		}
		if _, set := os.LookupEnv(name); !set {
			if err := os.Setenv(name, value); err != nil {
				return fmt.Errorf("%s:%d: %w", path, i+1, err)
			}
		}
	}
	return nil
}

// Duration is a time.Duration written as text ("10m", "720h").
type Duration time.Duration

func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(strings.TrimSpace(string(text)))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// SettingsPath is where the settings of a mem-grep home are.
func SettingsPath(home string) string { return filepath.Join(home, "config.toml") }

// LoadSettings reads the settings of a mem-grep home; a missing file means the defaults. An
// unknown key is an error: a misspelt setting must not be ignored silently.
func LoadSettings(home string) (Settings, error) {
	s := Settings{Daemon: DaemonSettings{Autostart: true}, Distill: DistillSettings{Pi: "pi", Idle: Duration(10 * time.Minute), Interval: Duration(5 * time.Minute), MaxCallsPerHour: 60,
		TTL: Duration(30 * 24 * time.Hour), MaxChars: 30000, Verify: VerifyLog}, Decide: Endpoint{Threshold: 0.9, SameThreshold: 0.9, ScopeThreshold: 0.7, Timeout: Duration(5 * time.Minute)}}
	path := SettingsPath(home)
	meta, err := toml.DecodeFile(path, &s)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("%s: %w", path, err)
	}
	if extra := meta.Undecoded(); len(extra) > 0 {
		return s, fmt.Errorf("%s: unknown setting %s", path, extra[0])
	}
	if v := s.Distill.Verify; v != VerifyOff && v != VerifyLog && v != VerifyOn {
		return s, fmt.Errorf("%s: distill.verify is %q: use off, log or on", path, v)
	}
	v := s.Decide.ForFast()
	for name, t := range map[string]float64{"threshold": s.Decide.Threshold, "same_threshold": s.Decide.SameThreshold, "scope_threshold": s.Decide.ScopeThreshold, "fast.threshold": v.Threshold} {
		if t <= 0.5 || t >= 1 {
			return s, fmt.Errorf("%s: decide.%s must be above 0.5 and below 1", path, name)
		}
	}
	for name, t := range map[string]Duration{"timeout": s.Decide.Timeout, "fast.timeout": v.Timeout} {
		if t := time.Duration(t); t < 10*time.Second || t > 8*time.Minute {
			// three tries of more than eight minutes outlast the lock of a pass (lock.go: staleAfter)
			return s, fmt.Errorf("%s: decide.%s must be between 10s and 8m", path, name)
		}
	}
	if f := s.Decide.Floor(); f < 0 || f > 0.5 {
		return s, fmt.Errorf("%s: decide.fast.same_floor must be between 0 and 0.5", path)
	}
	if s.Decide.Fast != nil && !s.Decide.Configured() {
		return s, fmt.Errorf("%s: [decide.fast] needs decide.url: the other questions of a pass go there", path)
	}
	if s.Distill.MaxChars < 2000 {
		return s, fmt.Errorf("%s: distill.max_chars must be at least 2000", path)
	}
	return s, nil
}
