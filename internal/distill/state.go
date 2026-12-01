package distill

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// State is what the daemon remembers between passes and what mg mem status reports:
// $MG_HOME/state.json.
type State struct {
	path string
	// LastPass is when the last pass ended, Last what it did, LastError why it failed (if it did).
	LastPass  string `json:"last_pass,omitempty"`
	Last      Report `json:"last"`
	LastError string `json:"last_error,omitempty"`
	// Calls are the times of the distiller calls of the last hour: the daemon's budget.
	Calls []string `json:"calls,omitempty"`
}

// LoadState reads the state of a mem-grep home; a missing or unreadable file is an empty state.
func LoadState(home string) *State {
	s := &State{path: filepath.Join(home, "state.json")}
	if data, err := os.ReadFile(s.path); err == nil {
		_ = json.Unmarshal(data, s)
	}
	return s
}

// CallsSince counts the distiller calls after a moment and forgets the older ones.
func (s *State) CallsSince(t time.Time) int {
	var kept []string
	for _, c := range s.Calls {
		if ct, err := time.Parse(time.RFC3339, c); err == nil && ct.After(t) {
			kept = append(kept, c)
		}
	}
	s.Calls = kept
	return len(kept)
}

// Record notes a finished pass.
func (s *State) Record(rep Report, err error, now time.Time) {
	stamp := now.UTC().Format(time.RFC3339)
	s.LastPass, s.Last, s.LastError = stamp, rep, ""
	if err != nil {
		s.LastError = err.Error()
	}
	for i := 0; i < rep.Calls; i++ {
		s.Calls = append(s.Calls, stamp)
	}
}

// Save writes the state atomically.
func (s *State) Save() error {
	data, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	return writeAtomic(s.path, append(data, '\n'))
}
