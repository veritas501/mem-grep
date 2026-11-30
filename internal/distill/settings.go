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

// Settings are mgd's settings: $MG_HOME/config.toml. mg has none and never reads this file.
//
//	[distill]
//	model = "provider/model-id"      # the model the distiller's pi runs
//	# command = ["my-distiller"]     # instead of pi: reads the prompt on stdin, prints the answer
//	idle = "10m"                     # a session is over when nothing was written for this long
//	interval = "5m"                  # how often the daemon looks
//	max_calls_per_hour = 60
//	ttl = "720h"                     # how long a memory no user line backs stays live unreviewed
//	verify = "log"                   # check later sessions against such memories: off, log, on
//
//	[embed]                          # optional: near-duplicate detection
//	url = "http://host:8001/v1/embeddings"
//	model = "qwen3-embedding-8b"
//	api_key_env = "MLX_API_KEY"      # or api_key = "…" (keep the file private)
//	dup_threshold = 0.75             # cosine similarity from which two memories say the same
//
//	[rerank]                         # optional: mgd recall --task
//	url = "http://host:8020/v1/rerank"
//	model = "qwen3-reranker-4b"
//	api_key_env = "MLX_API_KEY"
type Settings struct {
	Distill DistillSettings `toml:"distill"`
	Embed   Endpoint        `toml:"embed"`
	Rerank  Endpoint        `toml:"rerank"`
}

// DistillSettings say how a pass runs.
type DistillSettings struct {
	Model           string   `toml:"model"`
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
	// DupThreshold is the cosine similarity from which two memories say the same ([embed] only).
	// The default, 0.75, comes from qwen3-embedding-8b: the same memory in other words or in the
	// other language scored 0.79 to 0.88, related but different memories 0.66 at most.
	DupThreshold float64 `toml:"dup_threshold"`
}

// Configured reports whether the endpoint can be called.
func (e Endpoint) Configured() bool { return e.URL != "" && e.Model != "" }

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
	s := Settings{Distill: DistillSettings{Idle: Duration(10 * time.Minute), Interval: Duration(5 * time.Minute), MaxCallsPerHour: 60,
		TTL: Duration(30 * 24 * time.Hour), MaxChars: 30000, Verify: VerifyLog}, Embed: Endpoint{DupThreshold: 0.75}}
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
	if s.Distill.MaxChars < 2000 {
		return s, fmt.Errorf("%s: distill.max_chars must be at least 2000", path)
	}
	return s, nil
}
