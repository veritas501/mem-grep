package distill

import (
	"fmt"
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
