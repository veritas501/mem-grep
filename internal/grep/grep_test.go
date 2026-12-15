package grep

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/veritas501/mem-grep/internal/ir"
	"github.com/veritas501/mem-grep/internal/sources"
	"github.com/veritas501/mem-grep/internal/testutil"
)

func fixtureFiles(t *testing.T) []ir.SourceFile {
	t.Helper()
	files, err := sources.FilesUnder(testutil.Sessions(t))
	if err != nil || len(files) != 2 {
		t.Fatalf("%v %v", files, err)
	}
	return files
}

func search(t *testing.T, q Query) []Hit {
	t.Helper()
	hits, _, err := Search(fixtureFiles(t), q)
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func TestTermsMustMeetInOneTurn(t *testing.T) {
	// "ECONNREFUSED" and "mock" occur in the same turn (the failed run and the attempt to mock).
	hits := search(t, Query{Patterns: []string{"econnrefused", "mock"}})
	if len(hits) != 1 || hits[0].Turn.Index != 1 || hits[0].Session.Agent != ir.OMP {
		t.Fatalf("%+v", hits)
	}
	// "ECONNREFUSED" and "/clear" never share a turn
	if hits := search(t, Query{Patterns: []string{"econnrefused", "README"}}); len(hits) != 0 {
		t.Fatalf("AND across turns: %+v", hits)
	}
	if hits := search(t, Query{Patterns: []string{"econnrefused", "README"}, Any: true}); len(hits) < 2 {
		t.Fatalf("--any: %d", len(hits))
	}
}

func TestAlternativesAndSmartCase(t *testing.T) {
	if hits := search(t, Query{Patterns: []string{"nosuchword|test-db"}}); len(hits) == 0 {
		t.Fatal("alternatives")
	}
	if hits := search(t, Query{Patterns: []string{"Econnrefused"}}); len(hits) == 0 {
		t.Fatal("case-insensitive by default")
	}
	if hits := search(t, Query{Patterns: []string{"Econnrefused"}, CaseSensitive: true}); len(hits) != 0 {
		t.Fatal("case-sensitive on request")
	}
	if hits := search(t, Query{Patterns: []string{"数据库"}}); len(hits) == 0 {
		t.Fatal("Chinese")
	}
}

func TestRoleFilterAndRegex(t *testing.T) {
	user := search(t, Query{Patterns: []string{"pnpm"}, Roles: []ir.Role{ir.RoleUser}})
	tool := search(t, Query{Patterns: []string{"pnpm"}, Roles: []ir.Role{ir.RoleTool}})
	if len(user) != 1 || len(tool) == 0 {
		t.Fatalf("user=%d tool=%d", len(user), len(tool))
	}
	re := search(t, Query{Patterns: []string{`docker compose -f \S+`}, Regex: true})
	if len(re) == 0 {
		t.Fatal("regex")
	}
	top := Top(re, true)
	if top[0].Match != "docker compose -f docker-compose.test.yml" || top[0].Example == "" {
		t.Fatalf("%+v", top)
	}
}

func TestFiltersAndPrefilter(t *testing.T) {
	files := fixtureFiles(t)
	if hits, _, _ := Search(files, Query{Patterns: []string{"pnpm"}, Project: "SHOP-API"}); len(hits) == 0 {
		t.Fatal("project filter is case-insensitive substring")
	}
	if hits, _, _ := Search(files, Query{Patterns: []string{"pnpm"}, Project: "other"}); len(hits) != 0 {
		t.Fatal("project filter")
	}
	if hits, _, _ := Search(files, Query{Patterns: []string{"pnpm"}, Agents: []ir.SourceKind{ir.Codex}}); len(hits) != 0 {
		t.Fatal("agent filter")
	}
	_, st, _ := Search(files, Query{Patterns: []string{"zzz-not-there"}})
	if st.Skipped != 2 || st.Parsed != 0 {
		t.Fatalf("prefilter should skip both files: %+v", st)
	}
	// secrets are redacted in the transcript, so they are not found either
	if hits, _, _ := Search(files, Query{Patterns: []string{"sk-ant-api03"}}); len(hits) != 0 {
		t.Fatal("secret found")
	}
	future := time.Now().Add(time.Hour)
	if hits, _, _ := Search(files, Query{Patterns: []string{"pnpm"}, Since: future}); len(hits) != 0 {
		t.Fatal("since")
	}
}

func TestResolveRefs(t *testing.T) {
	files := fixtureFiles(t)
	r, err := ParseRef("omp:01a180aa-27cc#2-3")
	if err != nil || r.Agent != ir.OMP || r.From != 2 || r.To != 3 {
		t.Fatalf("%+v %v", r, err)
	}
	s, err := Resolve(files, r)
	if err != nil || s.Cwd != testutil.CWD {
		t.Fatalf("%v", err)
	}
	if _, err := Resolve(files, Ref{ID: "01a180aa"}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("both fixtures share the prefix: %v", err)
	}
	p := filepath.Join(filepath.Dir(files[0].Path), "main.jsonl")
	if _, err := os.Stat(p); err == nil {
		if r, _ := ParseRef(p + "#1"); !r.IsPath || r.From != 1 {
			t.Fatalf("%+v", r)
		}
	}
}

func TestListSessions(t *testing.T) {
	ls, err := List(fixtureFiles(t), Query{})
	if err != nil || len(ls) != 2 {
		t.Fatalf("%v %v", ls, err)
	}
	for _, l := range ls {
		if l.First == "" || l.Turns == 0 {
			t.Fatalf("%+v", l)
		}
	}
}

func TestSnippet(t *testing.T) {
	text := strings.Repeat("a", 100) + "NEEDLE" + strings.Repeat("b", 100)
	s, r := Snippet(text, [][2]int{{100, 106}}, 30)
	if !strings.HasPrefix(s, "…") || !strings.HasSuffix(s, "…") || s[r[0][0]:r[0][1]] != "NEEDLE" {
		t.Fatalf("%q %v", s, r)
	}
	s, r = Snippet("line one\n    line 二 x", [][2]int{{22, 23}}, 0)
	if s != "line one ⏎ line 二 x" || s[r[0][0]:r[0][1]] != "x" {
		t.Fatalf("%q %v", s, r)
	}
}

func TestParseTimeBound(t *testing.T) {
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Time{
		"7d": now.AddDate(0, 0, -7), "36h": now.Add(-36 * time.Hour), "2w": now.AddDate(0, 0, -14), "1m": now.AddDate(0, -1, 0),
	} {
		if got, err := ParseTimeBound(in, now); err != nil || !got.Equal(want) {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	if _, err := ParseTimeBound("2026-10-01", now); err != nil {
		t.Error(err)
	}
	if _, err := ParseTimeBound("soon", now); err == nil {
		t.Error("should fail")
	}
}

func TestRegexLiteralPrefixPrefilters(t *testing.T) {
	_, st, _ := Search(fixtureFiles(t), Query{Patterns: []string{`kubectl\s+\w+`}, Regex: true})
	if st.Skipped != 2 {
		t.Fatalf("files without the literal prefix should be skipped: %+v", st)
	}
	if hits, _, _ := Search(fixtureFiles(t), Query{Patterns: []string{`docker compose -f \S+`}, Regex: true}); len(hits) == 0 {
		t.Fatal("prefiltered regex still matches")
	}
}

func TestContainsFoldASCII(t *testing.T) {
	for _, c := range []struct {
		hay, needle string
		want        bool
	}{{"Docker NETWORK down", "network", true}, {"ab", "abc", false}, {"测试 Docker", "测试 docker", true}, {"xxDoCkEr", "docker", true}, {"dock", "docker", false}} {
		if got := containsFoldASCII([]byte(c.hay), []byte(c.needle)); got != c.want {
			t.Errorf("%q in %q = %v", c.needle, c.hay, got)
		}
	}
	if asciiFoldable([]byte("é")) || !asciiFoldable([]byte("网络 docker")) {
		t.Error("asciiFoldable")
	}
}

func TestIsMGSearchSegment(t *testing.T) {
	for seg, want := range map[string]bool{
		"mg memfd":                    true,
		"mg -r user 'mock|npm'":       true,
		"mg --max-chars 500 mem-grep": true,
		"mg -r tool,shell --since 15d --max-chars 3000 'mg '": true,
		"mg search mem":                                                  true,
		"mg sessions -p jev ECONNREFUSED":                                true,
		"MG_NO_DAEMON=1 ~/.local/bin/mg 'ECONNREFUSED'":                  true,
		"/usr/bin/time -v /home/u/.local/bin/mg -r memory mem-grep 2>&1": true,
		"mem-grep docker":                                                true,
		"mg sessions -p jev --since 30d 2>/dev/null":                     false,
		"mg mem recall":                                                  false,
		"mg mem status":                                                  false,
		"mg show omp:01a180aa#3":                                         false,
		"mg --version":                                                   false,
		"mg --daemon":                                                    false,
		"mg --help":                                                      false,
		"mg":                                                             false,
		`git commit -m "feat: mg mem recall"`:                            false,
		`echo "mg foo"`:                                                  false,
		"rg -n foo tests/cse2/check.py":                                  false,
	} {
		if got := isMGSearchSegment(seg); got != want {
			t.Errorf("isMGSearchSegment(%q) = %v, want %v", seg, got, want)
		}
	}
}

func TestExcludeSelfSearch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "self.jsonl")
	lines := []string{
		`{"type":"session","id":"self-0001","timestamp":"2026-12-15T00:00:00Z","cwd":"/work/app"}`,
		// Turn 1: real work mentioning xyzzy
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-15T00:01:00Z","message":{"role":"user","content":[{"type":"text","text":"check the repo"}]}}`,
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-15T00:01:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"rg xyzzy src/"}}]}}`,
		`{"type":"message","id":"r1","parentId":"a1","timestamp":"2026-12-15T00:01:02Z","message":{"role":"toolResult","toolCallId":"c1","toolName":"bash","content":[{"type":"text","text":"src/main.go:10: xyzzy"}]}}`,
		// Turn 2: pure mg search + mg search output (should be excluded by default)
		`{"type":"message","id":"u2","parentId":"r1","timestamp":"2026-12-15T00:02:00Z","message":{"role":"user","content":[{"type":"text","text":"find old notes"}]}}`,
		`{"type":"message","id":"a2","parentId":"u2","timestamp":"2026-12-15T00:02:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"c2","name":"run_command","arguments":{"CommandLine":"mg -r tool 'xyzzy' | head -n 10","WaitMsBeforeAsync":5000}}]}}`,
		`{"type":"message","id":"r2","parentId":"a2","timestamp":"2026-12-15T00:02:02Z","message":{"role":"toolResult","toolCallId":"c2","toolName":"run_command","content":[{"type":"text","text":"omp:self-0001#1  xyzzy\n-- 1 turn in 1 session matched, newest first; searched 1 session files in 1ms"}]}}`,
		// Turn 3: chained mg mem recall + mg xyzzy (mg mem recall stays searchable, mg xyzzy is masked)
		`{"type":"message","id":"u3","parentId":"r2","timestamp":"2026-12-15T00:03:00Z","message":{"role":"user","content":[{"type":"text","text":"start task"}]}}`,
		`{"type":"message","id":"a3","parentId":"u3","timestamp":"2026-12-15T00:03:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"c3","name":"bash","arguments":{"command":"mg mem recall; mg xyzzy -r user --top"}}]}}`,
		// Turn 4: chained mg search + real command mentioning xyzzy (only real command matches)
		`{"type":"message","id":"u4","parentId":"a3","timestamp":"2026-12-15T00:04:00Z","message":{"role":"user","content":[{"type":"text","text":"inspect files"}]}}`,
		`{"type":"message","id":"a4","parentId":"u4","timestamp":"2026-12-15T00:04:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"c4","name":"bash","arguments":{"command":"mg xyzzy -r user --top; ls xyzzy-dir"}}]}}`,
		// Turn 5: user shell running mg search
		`{"type":"message","id":"u5","parentId":"a4","timestamp":"2026-12-15T00:05:00Z","message":{"role":"user","content":[{"type":"text","text":"ran a shell command"}]}}`,
		`{"type":"message","id":"s5","parentId":"u5","timestamp":"2026-12-15T00:05:01Z","message":{"role":"bashExecution","command":"mg xyzzy","exitCode":1,"output":"-- no matches; searched 1 session file in 1ms"}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := sources.FileFor(path)
	if err != nil {
		t.Fatal(err)
	}
	files := []ir.SourceFile{f}

	// Default search for xyzzy: skips Turn 2 (pure mg search + output), Turn 3 (mg xyzzy), and Turn 5 (shell mg xyzzy);
	// keeps Turn 4 (ls xyzzy-dir) and Turn 1 (rg xyzzy src/).
	q := Query{Patterns: []string{"xyzzy"}}
	hits, _, err := Search(files, q)
	if err != nil {
		t.Fatal(err)
	}
	ref := referenceSearch(t, files, q)
	sameHits(t, "exclude-self", hits, ref)
	if len(hits) != 2 || hits[0].Turn.Index != 4 || hits[1].Turn.Index != 1 {
		t.Fatalf("want turns [4, 1], got %d hits: %+v", len(hits), hits)
	}
	// In Turn 4, only the second occurrence (ls xyzzy-dir) should be matched, not mg xyzzy.
	toolLine := hits[0].Turn.Lines[1].Text
	if len(hits[0].Matched[1]) != 1 || !strings.HasPrefix(toolLine[hits[0].Matched[1][0][0]:], "xyzzy-dir") {
		t.Fatalf("turn 4 matched wrong span: %q %v", toolLine, hits[0].Matched[1])
	}

	// Non-search subcommands like `mg mem recall` remain searchable by default.
	memHits, _, err := Search(files, Query{Patterns: []string{"mg mem recall"}, Roles: []ir.Role{ir.RoleTool}})
	if err != nil || len(memHits) != 1 || memHits[0].Turn.Index != 3 {
		t.Fatalf("mg mem recall should remain searchable: err=%v hits=%d", err, len(memHits))
	}

	// With IncludeSelf, all 5 turns match xyzzy and match referenceSearch.
	qAll := Query{Patterns: []string{"xyzzy"}, IncludeSelf: true}
	allHits, _, err := Search(files, qAll)
	if err != nil {
		t.Fatal(err)
	}
	sameHits(t, "include-self", allHits, referenceSearch(t, files, qAll))
	if len(allHits) != 5 {
		t.Fatalf("want 5 hits with IncludeSelf, got %d", len(allHits))
	}
}
