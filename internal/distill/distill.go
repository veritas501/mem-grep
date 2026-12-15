// Package distill is what "mg mem" and the daemon do: it finds the sessions nobody has read for memories yet (the
// ledger), has a distiller read their telling turns (pass.go), checks what it hands back and
// keeps the memories in the store mg searches.
//
// It holds no model. Judging what is worth keeping is done by a headless agent a pass starts (a pi
// of its own, see Distiller); everything a program can decide is decided here: which turns to
// show, whether the evidence exists and who wrote it, what may go live and for how long.
//
//	$MG_HOME/ledger.json       session key -> turns already processed
//	$MG_HOME/memories/<id>.md  the memories (read by mg's `mem` adapter and by mg mem recall)
//	$MG_HOME/lock              held by whoever is writing (lock.go)
package distill

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/veritas501/mem-grep/internal/grep"
	"github.com/veritas501/mem-grep/internal/ir"
	"github.com/veritas501/mem-grep/internal/sources"
	"github.com/veritas501/mem-grep/internal/util"
)

// ---------------------------------------------------------------------------
// Ledger
// ---------------------------------------------------------------------------

// Mark records how far a session has been processed.
type Mark struct {
	// Turns is the number of turns already read for memories.
	Turns int `json:"turns"`
	// MtimeMs is the session's modification time when it was marked: an unchanged session is
	// skipped without being opened.
	MtimeMs float64 `json:"mtime_ms"`
	At      string  `json:"at"`
	// Skipped: the first pass marked the session read without reading it (history). A later
	// pass with a backfill takes such marks back.
	Skipped bool `json:"skipped,omitempty"`
	// Fails counts the distiller's failures on the unread turns; after MaxFails the session is
	// marked read with Error, so that one bad session is not retried for ever. FailedAt is when
	// the last one was counted (pass.go: FailSpacing).
	Fails    int    `json:"fails,omitempty"`
	FailedAt string `json:"failed_at,omitempty"`
	Error    string `json:"error,omitempty"`
}

// Ledger maps session keys to marks.
type Ledger struct {
	path string
	// Started is when the first pass ran: what was already there then is history, not work
	// (Pass marks it read unless a backfill asks for it).
	Started  string          `json:"started,omitempty"`
	Sessions map[string]Mark `json:"sessions"`
}

// LoadLedger reads the ledger of a mem-grep home; a missing file is an empty ledger.
func LoadLedger(home string) (*Ledger, error) {
	l := &Ledger{path: filepath.Join(home, "ledger.json"), Sessions: map[string]Mark{}}
	data, err := os.ReadFile(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, l); err != nil {
		return nil, fmt.Errorf("%s: %w", l.path, err)
	}
	if l.Sessions == nil {
		l.Sessions = map[string]Mark{}
	}
	return l, nil
}

// Save writes the ledger atomically.
func (l *Ledger) Save() error {
	data, err := json.MarshalIndent(l, "", " ")
	if err != nil {
		return err
	}
	return writeAtomic(l.path, append(data, '\n'))
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ---------------------------------------------------------------------------
// Pending work
// ---------------------------------------------------------------------------

// Signals a turn can carry: cheap, deterministic hints that it may hold something worth keeping.
const (
	SignalCorrection = "correction" // the user corrected the agent or stated a rule
	SignalRecovered  = "recovered"  // a tool call failed and a later one succeeded
	SignalRewound    = "rewound"    // the user went back and abandoned a path
	SignalAborted    = "aborted"    // the user interrupted the agent
)

var correctionRe = regexp.MustCompile(`(?i)不要|别(再|用|把|去|动|改|删|加|\s)|不对|不是这|错了|应该|以后|一律|必须|记住|always|never|don'?t|do not|instead|wrong|prefer|remember|from now on|stop `)

// TurnSignals returns the signals of one turn, in a fixed order.
func TurnSignals(t grep.Turn) []string {
	seen := map[string]bool{}
	failed := false
	for _, l := range t.Lines {
		switch {
		case l.Role == ir.RoleUser && correctionRe.MatchString(l.Text):
			seen[SignalCorrection] = true
		case l.Role == ir.RoleResult && l.Success != nil && !*l.Success:
			failed = true
		case l.Role == ir.RoleResult && l.Success != nil && *l.Success && failed:
			seen[SignalRecovered] = true
		case l.Role == ir.RoleNote && strings.HasPrefix(l.Text, "[branch:"):
			seen[SignalRewound] = true
		case l.Role == ir.RoleNote && strings.Contains(l.Text, "aborted by the user"):
			seen[SignalAborted] = true
		}
	}
	var out []string
	for _, s := range []string{SignalCorrection, SignalRecovered, SignalRewound, SignalAborted} {
		if seen[s] {
			out = append(out, s)
		}
	}
	return out
}

// Pending is a session with turns not yet processed.
type Pending struct {
	Info grep.SessionInfo
	// Turns are all turns of the session; the unprocessed ones start at index Done.
	Turns   []grep.Turn
	Done    int
	Signals map[string]int // over the unprocessed turns
	LastTS  string
	MtimeMs float64
}

// Options select the sessions FindPending looks at.
type Options struct {
	Agents  []ir.SourceKind
	Project string
	// Idle leaves out sessions written less than this long ago: they may still be going on.
	Idle time.Duration
	Now  time.Time
	// Since and Until bound the session's last activity; zero means unbounded.
	Since, Until time.Time
}

// conversation reports whether a file can hold a conversation worth distilling: not a subagent's
// session (its lesson is in the parent's), not a memory.
func conversation(f ir.SourceFile) bool {
	return f.ParentKey == "" && !f.IsAdvisor && f.Kind != ir.Mem
}

// settled is a session file FindPending opened and found no unread turns in, so a pass can
// advance its mtime in the ledger instead of re-parsing it on every tick.
type settled struct {
	key     string
	mtimeMs float64
}

// FindPending opens the sessions that changed since they were marked and returns those with
// unprocessed turns, most recent first.
func FindPending(files []ir.SourceFile, l *Ledger, opt Options) []Pending {
	out, _ := findPending(files, l, opt)
	return out
}

func findPending(files []ir.SourceFile, l *Ledger, opt Options) ([]Pending, []settled) {
	agents := map[ir.SourceKind]bool{}
	for _, a := range opt.Agents {
		agents[a] = true
	}
	project := strings.ToLower(opt.Project)
	// Cheap checks first, on what the listing already knows; the sessions left are opened in
	// parallel (a first run over a long history opens every one of them).
	var todo []ir.SourceFile
	for _, f := range files {
		if !conversation(f) || (len(agents) > 0 && !agents[f.Kind]) {
			continue
		}
		if mark, marked := l.Sessions[f.Key]; marked && f.MtimeMs <= mark.MtimeMs {
			continue
		}
		if opt.Idle > 0 && float64(opt.Now.UnixNano())/1e6-f.MtimeMs < float64(opt.Idle.Milliseconds()) {
			continue
		}
		// a session last written before Since has no activity after it
		if !opt.Since.IsZero() && f.MtimeMs < float64(opt.Since.UnixNano())/1e6 {
			continue
		}
		todo = append(todo, f)
	}
	results := make([]*Pending, len(todo))
	unchanged := make([]*settled, len(todo))
	var wg sync.WaitGroup
	next := make(chan int)
	for w := 0; w < runtime.GOMAXPROCS(0); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				p, ok, readable := openSession(todo[i], l.Sessions[todo[i].Key].Turns)
				if !ok || len(p.Turns) <= p.Done {
					if readable {
						unchanged[i] = &settled{key: todo[i].Key, mtimeMs: todo[i].MtimeMs}
					}
					continue
				}
				if project != "" && !strings.Contains(strings.ToLower(p.Info.Cwd), project) {
					continue
				}
				if last, ok := util.ParseTime(p.LastTS); ok && ((!opt.Since.IsZero() && last.Before(opt.Since)) || (!opt.Until.IsZero() && !last.Before(opt.Until))) {
					continue
				}
				results[i] = &p
			}
		}()
	}
	for i := range todo {
		next <- i
	}
	close(next)
	wg.Wait()
	var out []Pending
	for _, p := range results {
		if p != nil {
			out = append(out, *p)
		}
	}
	var done []settled
	for _, u := range unchanged {
		if u != nil {
			done = append(done, *u)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastTS > out[j].LastTS })
	return out, done
}

// open parses a session into a Pending; ok is false for what is not a conversation.
func open(f ir.SourceFile, done int) (Pending, bool) {
	p, ok, _ := openSession(f, done)
	return p, ok
}

// openSession parses a session; readable is false only when opening failed (transient I/O error),
// so a pass knows whether an empty or unchanged file may have its mtime recorded in the ledger.
func openSession(f ir.SourceFile, done int) (Pending, bool, bool) {
	s, err := sources.Open(f)
	if err != nil {
		return Pending{}, false, false
	}
	if s == nil || s.SkipReason != "" {
		return Pending{}, false, true
	}
	lines := s.Lines(0)
	if len(lines) == 0 || lines[0].Role == ir.RoleMemory {
		return Pending{}, false, true
	}
	turns := grep.SplitTurns(lines)
	if done > len(turns) {
		done = len(turns)
	}
	p := Pending{Info: grep.Info(s, len(turns)), Turns: turns, Done: done, Signals: map[string]int{}, MtimeMs: f.MtimeMs}
	for _, t := range turns[done:] {
		for _, sig := range TurnSignals(t) {
			p.Signals[sig]++
		}
		if t.TS > p.LastTS {
			p.LastTS = t.TS
		}
	}
	return p, true, true
}

// OpenRef resolves a reference to a session and its progress.
func OpenRef(files []ir.SourceFile, l *Ledger, ref string) (Pending, grep.Ref, error) {
	r, err := grep.ParseRef(ref)
	if err != nil {
		return Pending{}, r, err
	}
	s, err := grep.Resolve(files, r)
	if err != nil {
		return Pending{}, r, err
	}
	p, ok := open(s.File, l.Sessions[s.File.Key].Turns)
	if !ok {
		return Pending{}, r, fmt.Errorf("%s: not a conversation", ref)
	}
	if p.MtimeMs == 0 {
		if st, err := os.Stat(s.File.Path); err == nil {
			p.MtimeMs = float64(st.ModTime().UnixNano()) / 1e6
		}
	}
	return p, r, nil
}

// MarkDone records that the first n turns of a session are processed.
func (l *Ledger) MarkDone(p Pending, n int, now time.Time) {
	if n > len(p.Turns) {
		n = len(p.Turns)
	}
	m := Mark{Turns: n, At: now.UTC().Format(time.RFC3339)}
	// Only a fully processed session may be skipped unopened while it does not change.
	if n == len(p.Turns) {
		m.MtimeMs = p.MtimeMs
	}
	l.Sessions[p.Info.Key] = m
}

// ---------------------------------------------------------------------------
// Memories and the store
// ---------------------------------------------------------------------------

// Memory is one distilled memory.
type Memory struct {
	ID          string
	Name        string
	Description string
	Type        string
	Project     string
	Evidence    []string
	Created     string
	// Origin is "auto" for what a pass distilled and "manual" for mg mem add.
	Origin string
	// Expires is when the memory stops being recalled (RFC 3339); empty means never. A pass sets
	// it on what no user line backs; mg mem accept clears it.
	Expires string
	// Reviewed is set by mg mem accept: a person has read it.
	Reviewed bool
	// Repo is the git remote of the project, so that the same repository in another directory
	// still gets the memory.
	Repo string
	// Anchors are strings of the memory's text by which later sessions are found that can
	// confirm or contradict it; Confirmed the turns that confirmed it ("ref#turn@day"); Disputed
	// the turn that contradicted it, which takes it out of recall (verify.go).
	Anchors   []string
	Confirmed []string
	Disputed  string
	Body      string
}

// Unreviewed reports whether the memory is on probation: derived from what an agent or a tool
// wrote, live until it expires unless someone accepts it.
func (m Memory) Unreviewed() bool { return m.Expires != "" && !m.Reviewed }

// Expired reports whether the memory is past its expiry.
func (m Memory) Expired(now time.Time) bool {
	t, ok := util.ParseTime(m.Expires)
	return ok && !now.Before(t)
}

// Types are the kinds of memory, as in Claude Code and ZCode.
var Types = []string{"user", "feedback", "project", "reference"}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,59}$`)

// MemoryID derives the file name of a memory: the same name in the same project is the same
// memory, so writing it again replaces it.
func MemoryID(project, name string) string {
	sum := sha256.Sum256([]byte(project + "\x00" + name))
	return hex.EncodeToString(sum[:])[:8] + "-" + name
}

// Validate checks a proposed memory and normalises it: text is redacted, the id is set.
// The evidence must already have been resolved by the caller.
func (m *Memory) Validate() error {
	m.Name = strings.TrimSpace(m.Name)
	m.Description = strings.Join(strings.Fields(util.Redact(m.Description)), " ")
	m.Body = strings.TrimSpace(util.Redact(m.Body))
	if !nameRe.MatchString(m.Name) {
		return fmt.Errorf("name %q: use lower-case words joined by hyphens (a-z, 0-9, -), 2 to 60 characters", m.Name)
	}
	ok := false
	for _, t := range Types {
		ok = ok || t == m.Type
	}
	if !ok {
		return fmt.Errorf("type %q: use one of %s", m.Type, strings.Join(Types, ", "))
	}
	if n := len([]rune(m.Description)); n < 10 || n > 240 {
		return fmt.Errorf("description: one line of 10 to 240 characters (got %d)", n)
	}
	if n := len([]rune(m.Body)); n < 20 || n > 4000 {
		return fmt.Errorf("body: 20 to 4000 characters (got %d)", n)
	}
	if len(m.Evidence) == 0 {
		return errors.New("evidence: name at least one turn the memory comes from (agent:id#turn)")
	}
	m.ID = MemoryID(m.Project, m.Name)
	return nil
}

// Format renders a memory file. The description is quoted, with no character that needs escaping.
func (m Memory) Format() string {
	quote := func(s string) string {
		return `"` + strings.NewReplacer(`"`, `'`, `\`, `/`).Replace(s) + `"`
	}
	var b strings.Builder
	fmt.Fprintf(&b, "---\nname: %s\ndescription: %s\ntype: %s\nproject: %s\nevidence: [%s]\ncreated: %s\n",
		m.Name, quote(m.Description), m.Type, `"`+m.Project+`"`, strings.Join(m.Evidence, ", "), m.Created)
	for _, kv := range [][2]string{{"origin", m.Origin}, {"expires", m.Expires}, {"repo", m.Repo}} {
		if kv[1] != "" {
			fmt.Fprintf(&b, "%s: %s\n", kv[0], kv[1])
		}
	}
	if m.Reviewed {
		b.WriteString("reviewed: true\n")
	}
	if len(m.Anchors) > 0 {
		anchors, _ := json.Marshal(m.Anchors)
		fmt.Fprintf(&b, "anchors: %s\n", anchors)
	}
	if len(m.Confirmed) > 0 {
		fmt.Fprintf(&b, "confirmed: [%s]\n", strings.Join(m.Confirmed, ", "))
	}
	if m.Disputed != "" {
		fmt.Fprintf(&b, "disputed: %s\n", m.Disputed)
	}
	fmt.Fprintf(&b, "---\n\n%s\n", m.Body)
	return b.String()
}

// Store is a mem-grep home.
type Store struct{ Home string }

func (s Store) MemoryDir() string { return filepath.Join(s.Home, "memories") }

// Put writes a validated memory into the store, replacing one of the same id.
func (s Store) Put(m Memory) error {
	return writeAtomic(filepath.Join(s.MemoryDir(), m.ID+".md"), []byte(m.Format()))
}

// Get reads one memory by its full id.
func (s Store) Get(id string) (Memory, bool) {
	data, err := os.ReadFile(filepath.Join(s.MemoryDir(), id+".md"))
	if err != nil {
		return Memory{}, false
	}
	return parseMemory(id, string(data)), true
}

func parseMemory(id, content string) Memory {
	f := sources.ParseMemoryFile(content)
	return Memory{ID: id, Name: f.Name, Description: f.Description, Type: f.Type, Project: f.Project, Evidence: f.Evidence,
		Created: f.Created, Origin: f.Origin, Expires: f.Expires, Reviewed: f.Reviewed, Repo: f.Repo,
		Anchors: f.Anchors, Confirmed: f.Confirmed, Disputed: f.Disputed, Body: f.Body}
}

// List reads the memories of a directory, oldest first.
func List(dir string) ([]Memory, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Memory
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		out = append(out, parseMemory(strings.TrimSuffix(e.Name(), ".md"), string(data)))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created < out[j].Created })
	return out, nil
}

// Pick returns the memories of a directory whose id starts with one of the given prefixes; an
// unknown or ambiguous prefix is an error.
func Pick(dir string, prefixes []string) ([]Memory, error) {
	all, err := List(dir)
	if err != nil {
		return nil, err
	}
	var out []Memory
	for _, p := range prefixes {
		var found []Memory
		for _, m := range all {
			if strings.HasPrefix(m.ID, p) {
				found = append(found, m)
			}
		}
		switch len(found) {
		case 0:
			return nil, fmt.Errorf("no memory %q in %s", p, dir)
		case 1:
			out = append(out, found[0])
		default:
			return nil, fmt.Errorf("%q is ambiguous (%d memories)", p, len(found))
		}
	}
	return out, nil
}

// Accept records that a person has read a memory and wants it kept: it no longer expires, and a
// dispute is settled in its favour.
func (s Store) Accept(m Memory) error {
	m.Reviewed, m.Expires, m.Disputed = true, "", ""
	return s.Put(m)
}

// Remove deletes a memory from a store's directory.
func Remove(dir, id string) error {
	return os.Remove(filepath.Join(dir, id+".md"))
}

// ResolveEvidence checks that references name existing turns and returns them in their canonical
// form (agent:id#turn or #from-to) with the working directory of the first: a memory nobody can
// trace is not kept.
func ResolveEvidence(files []ir.SourceFile, refs []string) (canonical []string, cwd string, err error) {
	for _, e := range refs {
		r, err := grep.ParseRef(e)
		if err != nil {
			return nil, "", err
		}
		if r.From == 0 {
			return nil, "", fmt.Errorf("evidence %q: name the turn (agent:id#turn)", e)
		}
		s, err := grep.Resolve(files, r)
		if err != nil {
			return nil, "", fmt.Errorf("evidence %q: %w", e, err)
		}
		turns := grep.SplitTurns(s.Lines(0))
		if r.From > len(turns) || r.To > len(turns) {
			return nil, "", fmt.Errorf("evidence %q: the session has %d turns", e, len(turns))
		}
		if len(canonical) == 0 {
			cwd = s.Cwd
		}
		ref := fmt.Sprintf("%s#%d", grep.Info(s, len(turns)).Ref(), r.From)
		if r.To > r.From {
			ref += fmt.Sprintf("-%d", r.To)
		}
		canonical = append(canonical, ref)
	}
	return canonical, cwd, nil
}

// transientRes are the marks of a fact that will not hold next month: such a memory misleads
// later sessions, so a pass drops it. (An address with a port, a scratch path, a long hexadecimal
// id, "yesterday".)
var transientRes = map[string]*regexp.Regexp{
	"an address with a port":  regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}:\d{2,5}\b`),
	"a temporary path":        regexp.MustCompile(`(?:^|[\s"'=(])/(?:tmp|var/tmp)/`),
	"a long hexadecimal id":   regexp.MustCompile(`\b[0-9a-fA-F]{20,}\b`),
	"a relative date or time": regexp.MustCompile(`(?i)\byesterday\b|\btomorrow\b|昨天|明天|刚才|刚刚`),
}

// Transient names what in a memory's text is tied to one moment, or returns "".
func Transient(m Memory) string {
	text := m.Description + "\n" + m.Body
	var found []string
	for what, re := range transientRes {
		if re.MatchString(text) {
			found = append(found, what)
		}
	}
	sort.Strings(found)
	return strings.Join(found, ", ")
}
