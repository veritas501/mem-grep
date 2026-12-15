package distill

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/veritas501/mem-grep/internal/grep"
	"github.com/veritas501/mem-grep/internal/ir"
)

func turn(index int, lines ...ir.Line) grep.Turn { return grep.Turn{Index: index, Lines: lines} }

func user(text string) ir.Line  { return ir.Line{Role: ir.RoleUser, Text: "USER: " + text} }
func agent(text string) ir.Line { return ir.Line{Role: ir.RoleAssistant, Text: "ASSISTANT: " + text} }

// Only turns with a signal, and their neighbours, are shown; a long session is cut into pieces
// that say how far the session is read once each is done.
func TestExcerpts(t *testing.T) {
	if got := excerpts(Pending{Turns: []grep.Turn{turn(1, user("rename this function"), agent("done"))}}, 30000); got != nil {
		t.Fatalf("no signal, no excerpt: %+v", got)
	}
	long := strings.Repeat("x", 900)
	var turns []grep.Turn
	for i := 1; i <= 9; i++ {
		text := "go on " + long
		if i == 2 || i == 7 {
			text = "never do that again " + long
		}
		turns = append(turns, turn(i, user(text), agent("ok")))
	}
	// turns 1-2 were read before: turn 2's signal no longer counts, turn 7's does
	parts := excerpts(Pending{Turns: turns, Done: 2}, 2500)
	if len(parts) != 2 {
		t.Fatalf("%d parts", len(parts))
	}
	shown := parts[0].text + parts[1].text
	for i := 1; i <= 9; i++ {
		if got, want := strings.Contains(shown, fmt.Sprintf("--- turn %d", i)), i >= 6 && i <= 8; got != want {
			t.Fatalf("turn %d shown: %v\n%s", i, got, shown)
		}
	}
	if !strings.Contains(shown, "--- turn 7  [correction]") || !strings.Contains(shown, "[7.1] USER: never do that again") {
		t.Fatalf("%s", shown)
	}
	if parts[0].last != 7 || parts[1].last != 9 {
		t.Fatalf("read up to %d, then %d", parts[0].last, parts[1].last)
	}
	if parts[1].lines["8.2"].Role != ir.RoleAssistant || parts[0].lines["8.2"].Text != "" {
		t.Fatalf("each part knows its own lines: %+v", parts[1].lines)
	}
	// a secret in a line never reaches the distiller
	leak := excerpts(Pending{Turns: []grep.Turn{turn(1, user("never commit the key sk-abcdefghijklmnopqrstuvwxyz012345"))}}, 30000)
	if strings.Contains(leak[0].text, "sk-abc") || !strings.Contains(leak[0].text, "[REDACTED]") {
		t.Fatalf("%s", leak[0].text)
	}
}

func TestParseCandidates(t *testing.T) {
	for answer, want := range map[string]int{
		`[]`:                               0,
		"Nothing.\n```json\n[]\n```":       0,
		`See [1.2]: [{"name":"a-b"}] done`: 1,
		`[{"name":"a"},{"name":"b"}]`:      2,
	} {
		got, err := parseCandidates(answer)
		if err != nil || len(got) != want {
			t.Errorf("%q: %d %v", answer, len(got), err)
		}
	}
	if _, err := parseCandidates("no memories here"); err == nil {
		t.Error("an answer without an array is an error")
	}
}

// A memory on probation never replaces one that is trusted; otherwise the new text wins.
func TestMerge(t *testing.T) {
	soon := time.Now().Add(time.Hour).Format(time.RFC3339)
	userBacked := Memory{Origin: "auto", Body: "old", Evidence: []string{"omp:a#1"}}
	derived := Memory{Origin: "auto", Expires: soon, Body: "new", Evidence: []string{"omp:b#2"}}
	if _, keep := merge(userBacked, derived); keep {
		t.Fatal("a derived memory replaced one the user backs")
	}
	if _, keep := merge(Memory{Origin: "manual", Body: "old"}, derived); keep {
		t.Fatal("a derived memory replaced one written by hand")
	}
	accepted := Memory{Origin: "auto", Reviewed: true, Body: "old", Evidence: []string{"omp:a#1"}}
	if _, keep := merge(accepted, derived); keep {
		t.Fatal("a derived memory replaced an accepted one")
	}
	m, keep := merge(derived, Memory{Origin: "auto", Body: "newer", Evidence: []string{"omp:c#3", "omp:b#2"}})
	if !keep || m.Body != "newer" || strings.Join(m.Evidence, " ") != "omp:c#3 omp:b#2" || m.Expires != "" {
		t.Fatalf("%+v %v", m, keep)
	}
	if m, keep = merge(accepted, Memory{Origin: "auto", Body: "refined"}); !keep || !m.Reviewed {
		t.Fatalf("refining an accepted memory keeps it accepted: %+v %v", m, keep)
	}
}

func TestTransient(t *testing.T) {
	for body, want := range map[string]string{
		"Start test-db with docker compose before the tests.": "",
		"The device is at 192.168.1.20:5555 right now.":       "an address with a port",
		"The log is in /tmp/build-123/out.log":                "a temporary path",
		"昨天改过的配置不要再动":                                         "a relative date or time",
		"Use commit 3f9a1c2e5b7d4a6f8e0c1b2d3a4f5e6d7c8b9a0f": "a long hexadecimal id",
		"The release notes live in docs/tmp/notes.md":         "",
	} {
		if got := Transient(Memory{Body: body}); got != want {
			t.Errorf("%q: %q, want %q", body, got, want)
		}
	}
}

// Anchors must be in the memory's own text; the lease doubles with each confirmation, up to six
// times the TTL.
func TestAnchorsAndLease(t *testing.T) {
	m := Memory{Description: "test-db listens on 5433", Body: "The setting is in .env.test."}
	got := anchorsOf(m, []string{" 5433 ", "5433", ".env.test", "to", "elsewhere", `in "quotes"`, "test-db", "listens on", "setting", "The setting"})
	if strings.Join(got, "|") != "5433|.env.test|test-db|listens on|setting" {
		t.Fatalf("%q", got)
	}
	day := 24 * time.Hour
	for n, want := range []time.Duration{30 * day, 60 * day, 120 * day, 180 * day, 180 * day} {
		if got := lease(30*day, n); got != want {
			t.Errorf("after %d confirmations: %s, want %s", n, got, want)
		}
	}
}

// Only lines that can prove something count when a memory is checked.
func TestProving(t *testing.T) {
	yes, no := true, false
	call := func(text string) ir.Line { return ir.Line{Role: ir.RoleTool, Text: "  → " + text} }
	result := func(ok *bool, text string) ir.Line { return ir.Line{Role: ir.RoleResult, Success: ok, Text: text} }
	lines := []ir.Line{
		user("run the tests"),                                            // 0: the user
		agent("the port is 5433"),                                        // 1: the agent says so
		call("bash(pnpm test)"), result(&no, "  ✗ bash failed: refused"), // 2, 3: a failure proves nothing
		call("bash(make up)"), call("bash(pnpm test)"), result(&yes, "  ✓ bash: up"), result(nil, "  ✓ bash: 42 passed"), // 4-7: all worked
		call("read(a)"), call("read(b)"), result(nil, "  ✓ read: a"), result(nil, "  ✗ read failed: no b"), // 8-11: one of two failed
		call("bash(sleep 100)"),                               // 12: no result yet
		{Role: ir.RoleShell, Text: "USER SHELL $ git status"}, // 13: the user's shell
	}
	want := []bool{true, false, false, false, true, true, true, true, false, false, true, false, false, true}
	got := proving(lines)
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d (%s): %v, want %v", i, lines[i].Text, got[i], want[i])
		}
	}
}

// Many global habits must not crowd out this project's memories or task-relevant facts, and
// RecallText must keep room for this project when maxChars is tight.
func TestRecallBalanceAndTask(t *testing.T) {
	store := Store{Home: t.TempDir()}
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	put := func(m Memory) {
		t.Helper()
		m.Origin = "auto"
		m.Evidence = []string{"omp:a#1"}
		if err := m.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := store.Put(m); err != nil {
			t.Fatal(err)
		}
	}
	// 20 newer global feedback habits
	for i := 0; i < 20; i++ {
		put(Memory{
			Name:        fmt.Sprintf("global-rule-%02d", i),
			Type:        "feedback",
			Description: fmt.Sprintf("global habit number %02d for every project", i),
			Body:        strings.Repeat("global rule body text ", 20),
			Created:     now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339),
		})
	}
	// 6 older project feedback habits and 6 project reference facts
	for i := 0; i < 6; i++ {
		put(Memory{
			Name:        fmt.Sprintf("proj-rule-%02d", i),
			Type:        "feedback",
			Project:     "/work/app",
			Description: fmt.Sprintf("project feedback rule %02d for app", i),
			Body:        "Apply this rule in /work/app.",
			Created:     now.Add(-time.Duration(24+i) * time.Hour).Format(time.RFC3339),
		})
		put(Memory{
			Name:        fmt.Sprintf("proj-fact-%02d", i),
			Type:        "reference",
			Project:     "/work/app",
			Description: fmt.Sprintf("project reference fact %02d about app", i),
			Body:        fmt.Sprintf("Detailed reference fact %02d about /work/app.", i),
			Created:     now.Add(-time.Duration(24+i) * time.Hour).Format(time.RFC3339),
		})
	}

	ms, warn, err := Recall(context.Background(), store, RecallOptions{Cwd: "/work/app", Limit: 12, Now: now})
	if err != nil || warn != nil || len(ms) != 12 {
		t.Fatalf("recall: len=%d warn=%v err=%v", len(ms), warn, err)
	}
	var nGlob, nProjRule, nProjFact int
	for _, m := range ms {
		switch {
		case m.Project == "":
			nGlob++
		case habit(m):
			nProjRule++
		default:
			nProjFact++
		}
	}
	if nGlob != 4 || nProjRule != 4 || nProjFact != 4 {
		t.Fatalf("want 4 global, 4 project rules, 4 project facts; got %d, %d, %d", nGlob, nProjRule, nProjFact)
	}

	// RecallText with tight maxChars still renders This project alongside Every project and includes short IDs
	text, left := RecallText(ms, 1500)
	if !strings.Contains(text, "## Every project") || !strings.Contains(text, "## This project") || !strings.Contains(text, "[id: ") || left == 0 {
		t.Fatalf("RecallText tight budget (left=%d):\n%s", left, text)
	}

	// With --task, relevant facts are not truncated away by 20 global habits
	dec := func(_ context.Context, _ any, qs map[string]Question) (map[string]Answer, error) {
		ans := map[string]Answer{}
		for k, q := range qs {
			p := 0.05
			if strings.Contains(q.Instructions, "project reference fact 02") || strings.Contains(q.Instructions, "project reference fact 04") {
				p = 0.95
			}
			ans[k] = Answer{Noul: p}
		}
		return ans, nil
	}
	ms, warn, err = Recall(context.Background(), store, RecallOptions{Cwd: "/work/app", Task: "check app facts", Decide: dec, Threshold: 0.5, Limit: 12, Now: now})
	if err != nil || warn != nil {
		t.Fatalf("recall --task: warn=%v err=%v", warn, err)
	}
	found02, found04 := false, false
	for _, m := range ms {
		if m.Name == "proj-fact-02" {
			found02 = true
		}
		if m.Name == "proj-fact-04" {
			found04 = true
		}
	}
	if !found02 || !found04 {
		t.Fatalf("task-relevant facts crowded out: found02=%v found04=%v, got %d memories", found02, found04, len(ms))
	}
}

// A processed session whose file mtime advances without adding turns must have its mtime updated
// in the ledger during Pass so subsequent ticks do not re-open and re-parse it.
func TestPassAdvancesUnchangedMtime(t *testing.T) {
	home := t.TempDir()
	dir := t.TempDir()
	sessPath := filepath.Join(dir, "s1.jsonl")
	emptyPath := filepath.Join(dir, "empty.jsonl")
	content := "{\"type\":\"session\",\"id\":\"s1\",\"timestamp\":\"2026-12-01T00:00:00Z\",\"cwd\":\"/work/app\"}\n" +
		"{\"type\":\"message\",\"id\":\"m1\",\"parentId\":null,\"timestamp\":\"2026-12-01T00:00:01Z\",\"message\":{\"role\":\"user\",\"content\":[{\"type\":\"text\",\"text\":\"hello\"}]}}\n" +
		"{\"type\":\"message\",\"id\":\"m2\",\"parentId\":\"m1\",\"timestamp\":\"2026-12-01T00:00:02Z\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"hi\"}]}}\n"
	if err := os.WriteFile(sessPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyPath, []byte("{\"type\":\"session\",\"id\":\"e1\",\"timestamp\":\"2026-12-01T00:00:00Z\",\"cwd\":\"/work/app\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	now := t2.Add(time.Hour)

	l := &Ledger{path: filepath.Join(home, "ledger.json"), Started: t1.Format(time.RFC3339), Sessions: map[string]Mark{
		sessPath: {Turns: 1, MtimeMs: float64(t1.UnixNano()) / 1e6, At: t1.Format(time.RFC3339)},
	}}
	if err := l.Save(); err != nil {
		t.Fatal(err)
	}

	files := []ir.SourceFile{
		{Kind: ir.OMP, Path: sessPath, Key: sessPath, MtimeMs: float64(t2.UnixNano()) / 1e6},
		{Kind: ir.OMP, Path: emptyPath, Key: emptyPath, MtimeMs: float64(t2.UnixNano()) / 1e6},
	}
	set, err := LoadSettings(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Pass(context.Background(), files, Store{Home: home}, set, PassOptions{Options: Options{Idle: 10 * time.Minute, Now: now}}); err != nil {
		t.Fatal(err)
	}

	l2, err := LoadLedger(home)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := l2.Sessions[sessPath].MtimeMs, float64(t2.UnixNano())/1e6; got != want {
		t.Fatalf("sessPath mtime not advanced: got %v, want %v", got, want)
	}
	if got, want := l2.Sessions[emptyPath].MtimeMs, float64(t2.UnixNano())/1e6; got != want {
		t.Fatalf("emptyPath mtime not recorded: got %v, want %v", got, want)
	}
	pending, unchanged := findPending(files, l2, Options{Idle: 10 * time.Minute, Now: now})
	if len(pending) != 0 || len(unchanged) != 0 {
		t.Fatalf("next tick should open 0 files: pending=%d unchanged=%d", len(pending), len(unchanged))
	}
}

// Suspected contradictions from the fast model are double-checked by the main model with turn
// context (never assistant prose), and project facts graduate from probation after three distinct
// days of independent confirmations.
func TestVerifyTwoStageAndGraduation(t *testing.T) {
	store := Store{Home: t.TempDir()}
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	set := Settings{
		Distill: DistillSettings{TTL: Duration(30 * 24 * time.Hour), Verify: VerifyOn},
		Decide:  Endpoint{Threshold: 0.9, Fast: &FastEndpoint{Threshold: 0.85}},
	}
	yes := true
	p := Pending{
		Info: grep.SessionInfo{Agent: ir.OMP, ID: "01a20000-1111", Cwd: "/work/app"},
		Turns: []grep.Turn{
			turn(1,
				user("restart sysapp-monitor-pg and check postgres"),
				agent("ASSISTANT: restarting sysapp-monitor-pg now"),
				ir.Line{Role: ir.RoleTool, TS: "2026-12-15T00:00:01Z", Text: "  → bash(command=docker stop sysapp-monitor-pg && docker start sysapp-monitor-pg)"},
				ir.Line{Role: ir.RoleResult, TS: "2026-12-15T00:00:02Z", Success: &yes, Text: "  ✓ bash: Container sysapp-monitor-pg Stopping ⏎ Container sysapp-monitor-pg Started"},
			),
		},
	}

	// 1. False-positive contradiction from fast model is rejected by main model with turn context,
	//    and memory graduates on its 3rd distinct-day confirmation.
	m := Memory{
		ID:          "11111111-pg-container",
		Name:        "pg-container",
		Description: "Postgres runs in docker container sysapp-monitor-pg",
		Type:        "reference",
		Project:     "/work/app",
		Evidence:    []string{"omp:00000000-0001#1"},
		Created:     "2026-12-01T00:00:00Z",
		Origin:      "auto",
		Expires:     "2027-01-01T00:00:00Z",
		Anchors:     []string{"sysapp-monitor-pg", "docker"},
		Confirmed:   []string{"omp:00000000-0002#1@2026-12-03", "omp:00000000-0003#1@2026-12-09"},
		Body:        "The database runs in docker container sysapp-monitor-pg.",
	}
	if err := store.Put(m); err != nil {
		t.Fatal(err)
	}
	checks := touched(p, []Memory{m}, now)
	if len(checks) != 1 {
		t.Fatalf("want 1 check, got %d", len(checks))
	}
	fast := func(_ context.Context, state any, _ map[string]Question) (map[string]Answer, error) {
		line := state.(map[string]string)["later_line"]
		if strings.Contains(line, "Stopping") {
			return map[string]Answer{"verdict": {Probabilities: map[string]float64{"contradicts": 0.92, "confirms": 0.02, "unrelated": 0.06}}}, nil
		}
		return map[string]Answer{"verdict": {Probabilities: map[string]float64{"confirms": 0.90, "contradicts": 0.01, "unrelated": 0.09}}}, nil
	}
	var sawTurnCtx string
	mainReject := func(_ context.Context, state any, _ map[string]Question) (map[string]Answer, error) {
		sawTurnCtx = state.(map[string]string)["turn_context"]
		return map[string]Answer{"verdict": {Probabilities: map[string]float64{"contradicts": 0.10, "unrelated": 0.90}}}, nil
	}
	confirmed, disputed, _, err := verify(context.Background(), p, checks, store, set, fast, mainReject, now, func(string, ...any) {})
	if err != nil || confirmed != 1 || disputed != 0 {
		t.Fatalf("reject+graduate: err=%v confirmed=%d disputed=%d", err, confirmed, disputed)
	}
	if !strings.Contains(sawTurnCtx, "restart sysapp-monitor-pg") || strings.Contains(sawTurnCtx, "ASSISTANT:") {
		t.Fatalf("turn_context should include user/tool lines and never assistant prose:\n%s", sawTurnCtx)
	}
	got, ok := store.Get(m.ID)
	if !ok || got.Disputed != "" || got.Expires != "" || len(got.Confirmed) != 3 {
		t.Fatalf("expected graduated, non-disputed memory: %+v", got)
	}

	// 2. Genuine contradiction confirmed by main model at >= 0.90 disputes the memory.
	m2 := m
	m2.ID, m2.Name, m2.Confirmed = "22222222-pg-old", "pg-old", nil
	if err := store.Put(m2); err != nil {
		t.Fatal(err)
	}
	checks2 := touched(p, []Memory{m2}, now)
	mainConfirm := func(_ context.Context, _ any, _ map[string]Question) (map[string]Answer, error) {
		return map[string]Answer{"verdict": {Probabilities: map[string]float64{"contradicts": 0.95, "unrelated": 0.05}}}, nil
	}
	confirmed, disputed, _, err = verify(context.Background(), p, checks2, store, set, fast, mainConfirm, now, func(string, ...any) {})
	if err != nil || confirmed != 0 || disputed != 1 {
		t.Fatalf("real contradict: err=%v confirmed=%d disputed=%d", err, confirmed, disputed)
	}
	if got2, _ := store.Get(m2.ID); got2.Disputed == "" {
		t.Fatalf("expected disputed memory: %+v", got2)
	}
}
