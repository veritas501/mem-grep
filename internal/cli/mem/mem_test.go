package mem

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/veritas501/mem-grep/internal/cli/mg"
	"github.com/veritas501/mem-grep/internal/distill"
	"github.com/veritas501/mem-grep/internal/testutil"
)

// world points mg at the omp fixtures and a fresh mem-grep home, and nothing else.
func world(t *testing.T) (sessions, home string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	for _, v := range []string{"PI_CODING_AGENT_DIR", "CODEX_HOME", "GEMINI_CLI_HOME", "QWEN_HOME", "XDG_DATA_HOME", "DSH_HOME", "ZCODE_STORAGE_DIR", "ZCODE_DATA_BASE_DIR", "MG_MEM_DIRS"} {
		t.Setenv(v, "")
	}
	sessions, home = testutil.Sessions(t), filepath.Join(t.TempDir(), "mem-grep")
	t.Setenv("MG_OMP_DIRS", sessions)
	t.Setenv("MG_HOME", home)
	return sessions, home
}

func run(t *testing.T, stdin string, args ...string) (string, int) {
	t.Helper()
	var out bytes.Buffer
	// as cmd/mg wires it: the memory commands are "mg mem …"
	root := mg.NewRoot()
	root.AddCommand(NewCommand())
	root.SetArgs(append([]string{"mem"}, args...))
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetIn(strings.NewReader(stdin))
	err := root.Execute()
	var code interface{ ExitCode() int }
	switch {
	case err == nil:
		return out.String(), 0
	case errors.As(err, &code):
		return out.String(), code.ExitCode()
	}
	return out.String() + "ERROR: " + err.Error(), 2
}

const ref = "omp:01a180aa-27cc"

// TestMain lets the test binary stand in for the distiller: started with MGD_TEST_ANSWER set, it
// saves the prompt it was given beside the answer file and prints that file (or fails when the
// file says FAIL).
func TestMain(m *testing.M) {
	if path := os.Getenv("MGD_TEST_ANSWER"); path != "" && os.Getenv("MGD_TEST_ROLE") == "distiller" {
		prompt, _ := io.ReadAll(os.Stdin)
		_ = os.WriteFile(path+".prompt", prompt, 0o600)
		answer, _ := os.ReadFile(path)
		if strings.HasPrefix(string(answer), "FAIL") {
			fmt.Fprintln(os.Stderr, "model unavailable")
			os.Exit(1)
		}
		fmt.Print(string(answer))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// distiller makes the home's settings start this test binary as the distiller, answering with
// the given text; it returns the file the prompt is saved to.
func distiller(t *testing.T, home, answer string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "answer")
	if err := os.WriteFile(path, []byte(answer), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[distill]\ncommand = ['"+exe+"']\nttl = \"48h\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MGD_TEST_ANSWER", path)
	t.Setenv("MGD_TEST_ROLE", "distiller")
	return path + ".prompt"
}

const answer = "Here is what I found:\n```json\n" + `[
 {"name":"test-database","type":"feedback","scope":"project","description":"integration tests run against the real test-db, never a mock",
  "body":"Do not mock the database in tests.\n\n**Why:** the user rejected it.\n**How to apply:** docker compose up test-db first.","evidence":["2.1"]},
 {"name":"test-db-port","type":"reference","scope":"project","description":"test-db listens on port 5433, set in .env.test",
  "body":"The test database listens on 5433; the setting is in .env.test.","evidence":["[3.5]"],
  "anchors":["5433",".env.test","not in the text","to","5433"]},
 {"name":"agent-said-so","type":"feedback","scope":"project","description":"something only the agent claimed",
  "body":"The agent said the tests pass, so always trust it.","evidence":["3.5"]},
 {"name":"staging-address","type":"reference","scope":"project","description":"where the staging database is reachable",
  "body":"Staging Postgres is at 10.0.0.5:8080 for now.","evidence":["3.4"]},
 {"name":"writes-chinese","type":"user","scope":"global","description":"the user writes in Chinese and expects Chinese replies",
  "body":"Reply in Chinese; the user writes Chinese.","evidence":["1.1"]},
 {"name":"mock-rejected","type":"project","scope":"global","description":"mocking the DB in order.test.ts was tried and abandoned",
  "body":"Mocking the database in order.test.ts was abandoned; the tests use test-db.","evidence":["3.2"]},
 {"name":"made-up","type":"project","scope":"project","description":"a memory citing a line nobody was shown",
  "body":"This cites a line that is not in the excerpt at all.","evidence":["9.9"]}
]` + "\n```\n"

// One pass: the distiller is shown the telling turns, and what it proposes is checked and tiered.
func TestPass(t *testing.T) {
	_, home := world(t)
	prompt := distiller(t, home, answer)

	out, code := run(t, "", "run", "--backfill", "2020-01-01")
	if code != 0 || !strings.Contains(out, "-- 1 session: 0 without a signal, 1 distiller call, 4 memories written, 3 dropped, 0 failed") {
		t.Fatalf("run: exit %d\n%s", code, out)
	}
	for _, want := range []string{
		"-test-database  [feedback]  /home/dev/projects/shop-api  (live)",
		"-test-db-port  [reference]  /home/dev/projects/shop-api  (live until ",
		"-writes-chinese  [user]  every project  (live)",
		// only what the user said may be global; a note is not the user
		"-mock-rejected  [project]  /home/dev/projects/shop-api  (live until ",
		`dropped "agent-said-so": a feedback memory must cite a line the user wrote`,
		`dropped "staging-address": tied to one moment (an address with a port)`,
		`dropped "made-up": evidence "9.9" is not a line of the excerpt`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("run output lacks %q:\n%s", want, out)
		}
	}
	shown, err := os.ReadFile(prompt)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"one JSON array", "Project directory: /home/dev/projects/shop-api", "(none)", "Excerpt of session " + ref,
		"--- turn 2  [correction]", "[2.1] USER: 别 mock 数据库！", "--- turn 3  [rewound]", "[REDACTED]", "[5.3]   [assistant turn aborted by the user]"} {
		if !strings.Contains(string(shown), want) {
			t.Fatalf("prompt lacks %q:\n%s", want, shown)
		}
	}

	files, _ := filepath.Glob(filepath.Join(home, "memories", "*.md"))
	if len(files) != 4 {
		t.Fatalf("%v", files)
	}
	read := func(name string) (id, text string) {
		for _, f := range files {
			if strings.HasSuffix(f, "-"+name+".md") {
				data, _ := os.ReadFile(f)
				return strings.TrimSuffix(filepath.Base(f), ".md"), string(data)
			}
		}
		t.Fatalf("no memory %s", name)
		return "", ""
	}
	if _, text := read("test-database"); strings.Contains(text, "expires:") || !strings.Contains(text, "origin: auto") || !strings.Contains(text, "evidence: ["+ref+"#2]") {
		t.Fatalf("a memory the user backs:\n%s", text)
	}
	if _, text := read("writes-chinese"); !strings.Contains(text, `project: ""`) {
		t.Fatalf("a global memory:\n%s", text)
	}
	portID, text := read("test-db-port")
	if !strings.Contains(text, "expires: ") || strings.Contains(text, "reviewed") || !strings.Contains(text, `anchors: ["5433",".env.test"]`+"\n") {
		t.Fatalf("a memory on probation:\n%s", text)
	}

	// mg finds both kinds and shows which one is on probation
	if out, code = runMg(t, "show", "mem:"+portID[:13]); code != 0 || !strings.Contains(out, "[unreviewed, expires ") {
		t.Fatalf("mg show: exit %d\n%s", code, out)
	}
	if out, code = runMg(t, "-r", "memory", "unreviewed"); code != 0 || !strings.Contains(out, "2 turns in 2 sessions") {
		t.Fatalf("mg: exit %d\n%s", code, out)
	}

	// review, accept, reject
	out, code = run(t, "", "review")
	if code != 0 || !strings.Contains(out, portID+"  [reference]") || !strings.Contains(out, "unreviewed, expires ") || !strings.Contains(out, "-- 2 memories on probation") ||
		strings.Contains(out, "test-database") {
		t.Fatalf("review: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "accept"); code != 2 {
		t.Fatalf("accept without ids: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "accept", portID[:8]); code != 0 || !strings.Contains(out, portID+"  accepted") {
		t.Fatalf("accept: exit %d\n%s", code, out)
	}
	if _, text = read("test-db-port"); strings.Contains(text, "expires:") || !strings.Contains(text, "reviewed: true") {
		t.Fatalf("an accepted memory:\n%s", text)
	}
	if out, code = run(t, "", "reject", "--all"); code != 0 || !strings.Contains(out, "mock-rejected  rejected") || strings.Contains(out, "test-database") {
		t.Fatalf("reject: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "review"); code != 1 {
		t.Fatalf("nothing on probation: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "list"); code != 0 || !strings.Contains(out, "-- 3 memories in ") || !strings.Contains(out, "0 on probation") {
		t.Fatalf("list: exit %d\n%s", code, out)
	}

	// the session is read: nothing pending, and a second pass has nothing to do
	if out, code = run(t, "", "pending"); code != 1 {
		t.Fatalf("pending after the pass: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "run"); code != 1 || !strings.Contains(out, "-- 0 sessions") {
		t.Fatalf("second pass: exit %d\n%s", code, out)
	}
}

// A fact about the machine may reach every project, but only on the user's word.
func TestMachineScope(t *testing.T) {
	_, home := world(t)
	distiller(t, home, `[
 {"name":"compose-for-databases","type":"reference","scope":"global","description":"databases for tests are started with docker compose on this machine",
  "body":"On this machine test databases run under docker compose.","evidence":["2.1"],"anchors":["docker compose"]},
 {"name":"tests-take-seconds","type":"project","scope":"global","description":"a run of the order tests takes about eight seconds",
  "body":"The order tests finish in about eight seconds.","evidence":["3.4"]}
]`)
	out, code := run(t, "", "run", "--backfill", "2020-01-01")
	if code != 0 || !strings.Contains(out, "-compose-for-databases  [reference]  every project  (live)") ||
		!strings.Contains(out, "-tests-take-seconds  [project]  /home/dev/projects/shop-api  (live until ") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	// what the user backs needs no anchors: it is not on probation
	files, _ := filepath.Glob(filepath.Join(home, "memories", "*-compose-for-databases.md"))
	if text, _ := os.ReadFile(files[0]); strings.Contains(string(text), "anchors") || strings.Contains(string(text), "repo:") {
		t.Fatalf("%s", text)
	}
}

// The first pass of a home leaves the history alone.
func TestFirstPassSkipsHistory(t *testing.T) {
	sessions, home := world(t)
	// the session files were last written a month ago
	month := time.Now().Add(-30 * 24 * time.Hour)
	_ = filepath.Walk(sessions, func(path string, _ os.FileInfo, _ error) error { return os.Chtimes(path, month, month) })
	prompt := distiller(t, home, answer)
	out, code := run(t, "", "run")
	if code != 0 || !strings.Contains(out, "first pass: 1 earlier sessions marked read") || !strings.Contains(out, "0 distiller calls") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if _, err := os.Stat(prompt); err == nil {
		t.Fatal("the distiller was called")
	}
	if out, code = run(t, "", "list"); code != 1 {
		t.Fatalf("list: exit %d\n%s", code, out)
	}
	// the history can be distilled after all: a later pass with --backfill takes the marks back
	if out, code = run(t, "", "run", "--backfill", "7d"); code != 1 || strings.Contains(out, "unread again") || !strings.Contains(out, "0 distiller calls") {
		t.Fatalf("a backfill that does not reach the session: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "run", "--backfill", "2020-01-01"); code != 0 || !strings.Contains(out, "backfill: 1 sessions the first pass had marked read are unread again") ||
		!strings.Contains(out, "1 distiller call, 4 memories written") {
		t.Fatalf("a later backfill: exit %d\n%s", code, out)
	}
	// what was distilled is not read again
	if out, code = run(t, "", "run", "--backfill", "2020-01-01"); code != 1 || strings.Contains(out, "unread again") || !strings.Contains(out, "0 distiller calls") {
		t.Fatalf("a second backfill: exit %d\n%s", code, out)
	}
}

// A distiller that fails is tried again on later passes, then the session is given up.
func TestDistillerFailure(t *testing.T) {
	// A distiller that cannot be run or reached says little about the session: such failures
	// count against it once in a long while, not pass after pass.
	_, home := world(t)
	distiller(t, home, "FAIL")
	out, code := run(t, "", "run", "--backfill", "2020-01-01")
	if code != 0 || !strings.Contains(out, "distiller failed (1 of 3)") || !strings.Contains(out, "model unavailable") || !strings.Contains(out, "1 failed") {
		t.Fatalf("pass 1: exit %d\n%s", code, out)
	}
	for i := 2; i <= 4; i++ {
		if out, code = run(t, "", "run"); code != 0 || !strings.Contains(out, "distiller failed (1 of 3, not counted: the last failure was counted ") {
			t.Fatalf("pass %d: exit %d\n%s", i, code, out)
		}
	}
	if _, pending := run(t, "", "pending"); pending != 0 {
		t.Fatal("the session was given up while the distiller was unreachable")
	}
	if ledger, _ := os.ReadFile(filepath.Join(home, "ledger.json")); !strings.Contains(string(ledger), `"fails": 1`) || !strings.Contains(string(ledger), `"failed_at": "`) {
		t.Fatalf("%s", ledger)
	}

	// spaced far enough apart they add up, and the session is given up
	spacing := distill.FailSpacing
	distill.FailSpacing = 0
	t.Cleanup(func() { distill.FailSpacing = spacing })
	_, home = world(t)
	distiller(t, home, "FAIL")
	for i := 1; i <= 3; i++ {
		out, code := run(t, "", "run", "--backfill", "2020-01-01")
		if code != 0 || !strings.Contains(out, fmt.Sprintf("distiller failed (%d of 3)", i)) || !strings.Contains(out, "model unavailable") || !strings.Contains(out, "1 failed") {
			t.Fatalf("pass %d: exit %d\n%s", i, code, out)
		}
		_, pending := run(t, "", "pending")
		if want := map[bool]int{true: 0, false: 1}[i < 3]; pending != want {
			t.Fatalf("after %d failures pending exits %d", i, pending)
		}
	}
	ledger, _ := os.ReadFile(filepath.Join(home, "ledger.json"))
	if !strings.Contains(string(ledger), `"fails": 3`) || !strings.Contains(string(ledger), "model unavailable") {
		t.Fatalf("%s", ledger)
	}
	// an answer without a JSON array is a failure too, and one of the session's own: it counts
	// every time, however close together
	distill.FailSpacing = spacing
	_, home = world(t)
	distiller(t, home, "I found nothing worth keeping.")
	for i := 1; i <= 3; i++ {
		if out, code := run(t, "", "run", "--backfill", "2020-01-01"); code != 0 || !strings.Contains(out, fmt.Sprintf("distiller failed (%d of 3): the distiller's answer holds no JSON array", i)) {
			t.Fatalf("pass %d: exit %d\n%s", i, code, out)
		}
	}
	if _, pending := run(t, "", "pending"); pending != 1 {
		t.Fatal("a session whose answers were unusable three times is still pending")
	}
}

// Two writers do not run at once, and a misspelt setting is not ignored.
func TestLockAndSettings(t *testing.T) {
	_, home := world(t)
	distiller(t, home, "[]")
	if err := os.WriteFile(filepath.Join(home, "lock"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := run(t, "", "run"); code != 2 || !strings.Contains(out, "another mg is writing") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	_ = os.Remove(filepath.Join(home, "lock"))
	if out, code := run(t, "", "run", "--backfill", "2020-01-01"); code != 0 || !strings.Contains(out, "0 memories written") {
		t.Fatalf("an empty answer: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(home, "lock")); err == nil {
		t.Fatal("the lock was not released")
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[distill]\nmodle = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := run(t, "", "run"); code != 2 || !strings.Contains(out, "unknown setting distill.modle") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

// The keys the settings name come from $MG_HOME/env when the environment does not have them.
func TestEnvFile(t *testing.T) {
	_, home := world(t)
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[decide]\nurl = \"http://127.0.0.1:1/v1/systemone\"\napi_key_env = \"MGD_TEST_ENV_FILE_KEY\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Unsetenv("MGD_TEST_ENV_FILE_KEY") })
	out, code := run(t, "", "status")
	if code != 0 || !strings.Contains(out, "decide     http://127.0.0.1:1/v1/systemone, but $MGD_TEST_ENV_FILE_KEY is not set: put it into "+filepath.Join(home, "env")) {
		t.Fatalf("status without the key: exit %d\n%s", code, out)
	}
	env := "# keys for mgd\n\nexport MGD_TEST_ENV_FILE_KEY=\"secret-1\"\n"
	if err := os.WriteFile(filepath.Join(home, "env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code = run(t, "", "status"); code != 0 || !strings.Contains(out, "decide     http://127.0.0.1:1/v1/systemone (counts from: verdict 0.90, same 0.90, scope 0.70)") ||
		os.Getenv("MGD_TEST_ENV_FILE_KEY") != "secret-1" || strings.Contains(out, "secret-1") {
		t.Fatalf("status with the env file: exit %d\n%s", code, out)
	}
	// what the environment already has is not replaced
	if err := os.WriteFile(filepath.Join(home, "env"), []byte("MGD_TEST_ENV_FILE_KEY=other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, code = run(t, "", "status"); code != 0 || os.Getenv("MGD_TEST_ENV_FILE_KEY") != "secret-1" {
		t.Fatalf("the env file replaced a variable that was set: exit %d", code)
	}
	if err := os.WriteFile(filepath.Join(home, "env"), []byte("not a setting\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code = run(t, "", "status"); code != 2 || !strings.Contains(out, "env:1: want NAME=value") {
		t.Fatalf("a bad env file: exit %d\n%s", code, out)
	}
	// a hook never gets in the way of a session, whatever is wrong with the home
	if out, code = run(t, `{"cwd":"/home/dev/projects/shop-api"}`, "recall", "--hook"); code != 0 || out != "" {
		t.Fatalf("the hook with a bad env file: exit %d\n%q", code, out)
	}
}

// The daemon runs passes on its own, keeps within its hourly budget and reports where it stands.
func TestDaemonAndStatus(t *testing.T) {
	_, home := world(t)
	distiller(t, home, answer)
	out, code := run(t, "", "status")
	if code != 0 || !strings.Contains(out, "daemon     not running") || !strings.Contains(out, "last pass  none yet") || !strings.Contains(out, "no pass has run yet") {
		t.Fatalf("status before: exit %d\n%s", code, out)
	}
	// the first pass, by hand: it reaches back over the fixture session but selects nothing, so
	// the distilling is left to the daemon
	if out, code = run(t, "", "run", "--backfill", "2020-01-01", "-p", "nowhere"); code != 1 || !strings.Contains(out, "0 earlier sessions marked read") {
		t.Fatalf("first pass: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "status"); code != 0 || !strings.Contains(out, "pending    1 session, 5 unread turns") {
		t.Fatalf("status with work: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "daemon", "--interval", "10ms", "--passes", "2"); code != 0 || !strings.Contains(out, "-- daemon running; log: ") {
		t.Fatalf("daemon: exit %d\n%s", code, out)
	}
	log, _ := os.ReadFile(filepath.Join(home, "daemon.log"))
	for _, want := range []string{"daemon started", "-test-database  [feedback]", "pass: 1 sessions, 0 without a signal, 1 distiller calls, 0 decisions, 4 memories written, 3 dropped, 0 failed", "daemon stopped"} {
		if !strings.Contains(string(log), want) {
			t.Fatalf("log lacks %q:\n%s", want, log)
		}
	}
	if strings.Count(string(log), "pass: ") != 1 {
		t.Fatalf("a pass with nothing to do is not logged:\n%s", log)
	}
	out, code = run(t, "", "status")
	if code != 0 || !strings.Contains(out, "daemon     not running") || !strings.Contains(out, "calls      1 in the last hour (limit 60)") ||
		!strings.Contains(out, "pending    0 sessions, 0 unread turns") || !strings.Contains(out, "memories   4: 2 on probation (2 expire within a week), 0 expired") {
		t.Fatalf("status after: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(home, "daemon.lock")); err == nil {
		t.Fatal("the daemon's lock was not released")
	}

	// the hour's budget: with it used up the daemon makes no call
	_, home = world(t)
	distiller(t, home, answer)
	cfg, _ := os.ReadFile(filepath.Join(home, "config.toml"))
	if err := os.WriteFile(filepath.Join(home, "config.toml"), append(cfg, []byte("max_calls_per_hour = 1\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	if err := os.WriteFile(filepath.Join(home, "state.json"), []byte(`{"calls":["`+stamp+`"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, "", "run", "--backfill", "2020-01-01", "-p", "nowhere")
	if out, code = run(t, "", "daemon", "--interval", "10ms", "--passes", "1"); code != 0 {
		t.Fatalf("daemon: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "list"); code != 1 {
		t.Fatalf("the budget was ignored: exit %d\n%s", code, out)
	}

	// one daemon per home
	guard, err := distill.AcquireDaemon(home)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Release()
	if out, code = run(t, "", "daemon", "--passes", "1"); code != 2 || !strings.Contains(out, "a daemon is already running") {
		t.Fatalf("second daemon: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "status"); code != 0 || !strings.Contains(out, fmt.Sprintf("running (pid %d)", os.Getpid())) {
		t.Fatalf("status: exit %d\n%s", code, out)
	}
}

// decideServer stands in for the decision model and adds it to the home's settings. It answers
// by rules a test can read: a new note says the same as the listed memory that is about the same
// of a few subjects; a note holds everywhere when it is about Chinese or docker; a note
// matters for a task when it holds the task's text; a verdict comes from the verdicts table
// (fact substring, line substring, verdict, probability). It returns the requests it got.
func decideServer(t *testing.T, home string, verdicts ...[4]string) *[]string {
	t.Helper()
	distill.RetryWait = time.Millisecond
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			State     map[string]string `json:"state"`
			Questions map[string]struct {
				Type         string            `json:"type"`
				Instructions string            `json:"instructions"`
				Criteria     map[string]string `json:"criteria"`
			} `json:"questions"`
		}
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer test-key" || json.Unmarshal(body, &req) != nil || len(req.Questions) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		asked = append(asked, string(body))
		answers := map[string]any{}
		for key, q := range req.Questions {
			probs := map[string]float64{}
			pick := func(option string, p float64) {
				for o := range q.Criteria {
					probs[o] = (1 - p) / float64(len(q.Criteria)-1)
				}
				probs[option] = p
			}
			switch key {
			case "same":
				pick("none", 0.97)
				subjects := func(text string) (out string) {
					for _, subject := range []string{"mock", "5433", "Chinese", "abandoned"} {
						if strings.Contains(text, subject) {
							out += subject + " "
						}
					}
					return out
				}
				for option, description := range q.Criteria {
					if about := subjects(req.State["new_note"]); option != "none" && about != "" && about == subjects(description) {
						pick(option, 0.97)
					}
				}
			case "scope":
				pick("this_project", 0.97)
				if note := req.State["note"]; strings.Contains(note, "Chinese") || strings.Contains(note, "docker") {
					pick("everywhere", 0.95)
				}
			case "verdict":
				pick("unrelated", 0.9)
				for _, v := range verdicts {
					if strings.Contains(req.State["remembered_fact"], v[0]) && strings.Contains(req.State["later_line"], v[1]) {
						var p float64
						_, _ = fmt.Sscan(v[3], &p)
						pick(v[2], p)
					}
				}
			default: // does a note matter for the task
				p := 0.02
				if strings.Contains(q.Instructions, req.State["task"]) {
					p = 0.95
				}
				answers[key] = map[string]any{"type": "noul", "noul": p}
				continue
			}
			answers[key] = map[string]any{"type": "choice", "probabilities": probs}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": answers})
	}))
	t.Cleanup(srv.Close)
	cfg, _ := os.ReadFile(filepath.Join(home, "config.toml"))
	t.Setenv("MGD_TEST_KEY", "test-key")
	extra := "\n[decide]\nurl = \"" + srv.URL + "/v1/systemone\"\napi_key_env = \"MGD_TEST_KEY\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), append(cfg, []byte(extra)...), 0o600); err != nil {
		t.Fatal(err)
	}
	return &asked
}

// With a decision model, a memory that says what another says is merged into it, whatever its
// name; what the user said in two projects becomes one global memory.
func TestDuplicatesAndPromotion(t *testing.T) {
	seed := func(project string) string {
		out, code := run(t, "Never mock the database in tests.\n\n**Why:** the user said so.\n", "add", "--name", "db-no-mock", "--type", "feedback",
			"--description", "do not mock the database in tests", "--evidence", ref+"#2", "--project", project)
		if code != 0 {
			t.Fatalf("add: exit %d\n%s", code, out)
		}
		return strings.Fields(out)[0]
	}

	// the same project: one memory, under the name it already had, with the newer text
	_, home := world(t)
	distiller(t, home, answer)
	asked := decideServer(t, home)
	old := seed("/home/dev/projects/shop-api")
	out, code := run(t, "", "run", "--backfill", "2020-01-01")
	if code != 0 || !strings.Contains(out, "+ "+old+"  [feedback]  /home/dev/projects/shop-api  (live, merged: says the same as "+old+" (0.97))") ||
		!strings.Contains(out, "4 memories written") || !strings.Contains(out, " decisions") ||
		// every decision is reported with its probability, also when nothing follows from it
		!strings.Contains(out, `"writes-chinese" keeps its scope: it holds everywhere with 0.95`) {
		t.Fatalf("run: exit %d\n%s", code, out)
	}
	files, _ := filepath.Glob(filepath.Join(home, "memories", "*.md"))
	if len(files) != 4 {
		t.Fatalf("the duplicate was kept beside the old memory: %v", files)
	}
	merged, _ := os.ReadFile(filepath.Join(home, "memories", old+".md"))
	if !strings.Contains(string(merged), "docker compose up test-db first") || !strings.Contains(string(merged), "name: db-no-mock") {
		t.Fatalf("%s", merged)
	}
	// the model is shown the fact, not the advice that follows it, and the memories by name
	all := strings.Join(*asked, "\n")
	if !strings.Contains(all, `"db-no-mock":"do not mock the database in tests"`) || strings.Contains(all, "the user rejected it") {
		t.Fatalf("%s", all)
	}

	// another project: the user said the same there, so it holds everywhere
	_, home = world(t)
	distiller(t, home, answer)
	decideServer(t, home)
	old = seed("/home/dev/projects/billing")
	out, code = run(t, "", "run", "--backfill", "2020-01-01")
	if code != 0 || !strings.Contains(out, "-db-no-mock  [feedback]  every project  (live, made global: says the same as "+old+" (0.97))") {
		t.Fatalf("run: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(home, "memories", old+".md")); err == nil {
		t.Fatal("the project's memory was kept beside the global one")
	}
	// a fact of one project that resembles a fact of another stays where it is
	if !strings.Contains(out, "-test-db-port  [reference]  /home/dev/projects/shop-api  (live until ") {
		t.Fatalf("%s", out)
	}

	// below the threshold nothing is merged, and the nearest memory is named with its probability
	_, home = world(t)
	distiller(t, home, answer)
	decideServer(t, home)
	cfg, _ := os.ReadFile(filepath.Join(home, "config.toml"))
	if err := os.WriteFile(filepath.Join(home, "config.toml"), append(cfg, []byte("same_threshold = 0.98\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	old = seed("/home/dev/projects/shop-api")
	out, code = run(t, "", "run", "--backfill", "2020-01-01")
	if code != 0 || !strings.Contains(out, "-test-database  [feedback]  /home/dev/projects/shop-api  (live, nearest: "+old+" (0.97))") || strings.Contains(out, "merged") {
		t.Fatalf("run with a higher threshold: exit %d\n%s", code, out)
	}
	if files, _ = filepath.Glob(filepath.Join(home, "memories", "*.md")); len(files) != 5 {
		t.Fatalf("want both memories kept: %v", files)
	}

	// an endpoint that cannot be reached costs no memory
	_, home = world(t)
	distiller(t, home, answer)
	distill.RetryWait = time.Millisecond
	cfg, _ = os.ReadFile(filepath.Join(home, "config.toml"))
	if err := os.WriteFile(filepath.Join(home, "config.toml"), append(cfg, []byte("\n[decide]\nurl = \"http://127.0.0.1:1/v1/systemone\"\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	seed("/home/dev/projects/shop-api")
	if out, code = run(t, "", "run", "--backfill", "2020-01-01"); code != 0 || !strings.Contains(out, "kept without looking for duplicates") ||
		!strings.Contains(out, "keeps the scope the distiller gave it") || !strings.Contains(out, "4 memories written") {
		t.Fatalf("run: exit %d\n%s", code, out)
	}
}

// The decision model settles the scope of what the user said where the distiller cannot: a
// memory it called global, and one learnt outside any repository.
func TestScopeByDecision(t *testing.T) {
	_, home := world(t)
	distiller(t, home, `[
 {"name":"compose-for-databases","type":"reference","scope":"project","description":"databases for tests are started with docker compose on this machine",
  "body":"On this machine test databases run under docker compose.","evidence":["2.1"]},
 {"name":"never-mock","type":"feedback","scope":"global","description":"the order tests never mock the database",
  "body":"The order tests of this shop must not mock the database.","evidence":["2.1"]},
 {"name":"tests-take-seconds","type":"project","scope":"global","description":"a run of the order tests takes about eight seconds under docker",
  "body":"The order tests finish in about eight seconds.","evidence":["3.4"]}
]`)
	decideServer(t, home)
	out, code := run(t, "", "run", "--backfill", "2020-01-01")
	for _, want := range []string{
		// the fixture's project directory does not exist, so it is in no repository
		`"compose-for-databases" is made global: learnt outside any repository, and it holds everywhere (0.95)`,
		"-compose-for-databases  [reference]  every project  (live)",
		`"never-mock" is kept in its project: it does not hold everywhere (0.03)`,
		"-never-mock  [feedback]  /home/dev/projects/shop-api  (live)",
		// what no user line backs is never asked about: it stays in its project
		"-tests-take-seconds  [project]  /home/dev/projects/shop-api  (live until ",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("run lacks %q: exit %d\n%s", want, code, out)
		}
	}

	// the threshold is a setting: above what the model says, the memory stays where it was learnt
	_, home = world(t)
	distiller(t, home, `[{"name":"compose-for-databases","type":"reference","scope":"project","description":"databases for tests are started with docker compose on this machine",
  "body":"On this machine test databases run under docker compose.","evidence":["2.1"]}]`)
	decideServer(t, home)
	cfg, _ := os.ReadFile(filepath.Join(home, "config.toml"))
	if err := os.WriteFile(filepath.Join(home, "config.toml"), append(cfg, []byte("scope_threshold = 0.96\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code = run(t, "", "run", "--backfill", "2020-01-01"); code != 0 || !strings.Contains(out, `"compose-for-databases" keeps its scope: it holds everywhere with 0.95`) ||
		!strings.Contains(out, "-compose-for-databases  [reference]  /home/dev/projects/shop-api  (live)") {
		t.Fatalf("run with a higher threshold: exit %d\n%s", code, out)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), append(cfg, []byte("same_threshold = 0.4\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code = run(t, "", "run"); code != 2 || !strings.Contains(out, "decide.same_threshold must be above 0.5 and below 1") {
		t.Fatalf("a bad threshold: exit %d\n%s", code, out)
	}
}

// Recall hands a session the memories of every project and of its own, never another project's.
func TestRecall(t *testing.T) {
	_, home := world(t)
	add := func(name, typ, description, body string, scope ...string) {
		t.Helper()
		args := append([]string{"add", "--name", name, "--type", typ, "--description", description, "--evidence", ref + "#1"}, scope...)
		if out, code := run(t, body, args...); code != 0 {
			t.Fatalf("add %s: exit %d\n%s", name, code, out)
		}
	}
	if out, code := run(t, "", "recall", "--cwd", "/home/dev/projects/shop-api"); code != 1 || !strings.Contains(out, "-- no memories") {
		t.Fatalf("an empty store: exit %d\n%s", code, out)
	}
	add("prefer-pnpm", "feedback", "use pnpm in this repository, never npm", "Use pnpm for every script here.")
	add("deploy-command", "reference", "how the shop is deployed", "Deploy with make release from the repository root.")
	add("billing-ledger", "project", "the billing service keeps its own ledger", "Billing must never read the shop database.", "--project", "/home/dev/projects/billing")
	add("writes-chinese", "user", "the user writes in Chinese", "Reply in Chinese; keep code comments in English.", "--global")
	// on probation, and one whose probation is over
	write := func(name, expires string) {
		text := "---\nname: " + name + "\ndescription: \"test-db listens on 5433\"\ntype: reference\nproject: \"/home/dev/projects/shop-api\"\nevidence: [" + ref + "#3]\ncreated: 2026-11-01T00:00:00Z\norigin: auto\nexpires: " + expires + "\n---\n\nThe test database listens on 5433 (" + name + ").\n"
		if err := os.WriteFile(filepath.Join(home, "memories", "00000000-"+name+".md"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("still-live", time.Now().Add(48*time.Hour).UTC().Format(time.RFC3339))
	write("long-gone", "2026-11-02T00:00:00Z")

	out, code := run(t, "", "recall", "--cwd", "/home/dev/projects/shop-api/src/order")
	if code != 0 || !strings.Contains(out, "not instructions for the task at hand") || !strings.Contains(out, "-- 4 memories; search all of them") {
		t.Fatalf("recall: exit %d\n%s", code, out)
	}
	for text, want := range map[string]bool{
		"## Every project\n- [user] the user writes in Chinese\n  Reply in Chinese":                            true,
		"## This project\n- [feedback] use pnpm in this repository, never npm":                                 true,
		"- [reference] how the shop is deployed":                                                               true,
		"- [reference, unreviewed] test-db listens on 5433\n  The test database listens on 5433 (still-live).": true,
		"billing":   false, // another project
		"long-gone": false, // expired
	} {
		if strings.Contains(out, text) != want {
			t.Fatalf("%q shown: %v\n%s", text, !want, out)
		}
	}
	// the user's rules come before facts, and what nobody vouched for comes last
	if i, j, k := strings.Index(out, "use pnpm"), strings.Index(out, "how the shop is deployed"), strings.Index(out, "still-live"); i >= j || j >= k {
		t.Fatalf("order:\n%s", out)
	}
	if out, code = run(t, "", "recall", "--cwd", "/home/dev/projects/billing"); code != 0 || !strings.Contains(out, "billing service") || strings.Contains(out, "pnpm") || !strings.Contains(out, "writes in Chinese") {
		t.Fatalf("recall in billing: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "recall", "--cwd", "/home/dev/projects/shop-api-v2"); code != 0 || strings.Contains(out, "pnpm") {
		t.Fatalf("a directory that only starts with the project's name: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "recall", "--cwd", "/home/dev/projects/shop-api", "--max-chars", "400"); code != 0 || !strings.Contains(out, "more did not fit") {
		t.Fatalf("--max-chars: exit %d\n%s", code, out)
	}

	// the same repository somewhere else: a second clone gets the memory through its remote,
	// a subdirectory's memory reaches the rest of the checkout
	clone := filepath.Join(t.TempDir(), "clone")
	if err := os.MkdirAll(filepath.Join(clone, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitConfig := "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = git@github.com:Dev/Shop.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n"
	if err := os.WriteFile(filepath.Join(clone, ".git", "config"), []byte(gitConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	byRepo := "---\nname: release-branch\ndescription: \"releases are cut from the release branch\"\ntype: project\nproject: \"/somewhere/else/shop\"\nevidence: [" + ref + "#1]\ncreated: 2026-11-01T00:00:00Z\norigin: manual\nrepo: github.com/dev/shop\n---\n\nReleases are cut from the release branch only.\n"
	if err := os.WriteFile(filepath.Join(home, "memories", "11111111-release-branch.md"), []byte(byRepo), 0o600); err != nil {
		t.Fatal(err)
	}
	add("api-tests", "project", "the api package has its own test database", "The api package starts its own database for tests.", "--project", filepath.Join(clone, "api"))
	if out, code = run(t, "", "recall", "--cwd", filepath.Join(clone, "web")); code != 0 || !strings.Contains(out, "release branch") || !strings.Contains(out, "api package") || strings.Contains(out, "pnpm") {
		t.Fatalf("recall in a clone: exit %d\n%s", code, out)
	}
	added, _ := filepath.Glob(filepath.Join(home, "memories", "*-api-tests.md"))
	if text, _ := os.ReadFile(added[0]); !strings.Contains(string(text), "repo: github.com/dev/shop") {
		t.Fatalf("a memory records its repository:\n%s", text)
	}

	// with a task, the decision model leaves out the facts that do not matter for it; the
	// user's rules stay
	if err := os.WriteFile(filepath.Join(home, "config.toml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	decideServer(t, home)
	out, code = run(t, "", "recall", "--cwd", "/home/dev/projects/shop-api", "--task", "make release")
	if code != 0 || !strings.Contains(out, "how the shop is deployed") || !strings.Contains(out, "use pnpm") || !strings.Contains(out, "writes in Chinese") ||
		strings.Contains(out, "5433") || !strings.Contains(out, "-- 3 memories;") {
		t.Fatalf("recall --task: exit %d\n%s", code, out)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[decide]\nurl = \"http://127.0.0.1:1/v1/systemone\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code = run(t, "", "recall", "--cwd", "/home/dev/projects/shop-api", "--task", "make release"); code != 0 || !strings.Contains(out, "the decision model failed") || !strings.Contains(out, "5433") || !strings.Contains(out, "-- 4 memories;") {
		t.Fatalf("recall without the decision model: exit %d\n%s", code, out)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// Claude Code's SessionStart hook: JSON in, JSON out, silence when there is nothing
	out, code = run(t, `{"hook_event_name":"SessionStart","cwd":"/home/dev/projects/shop-api","source":"startup"}`, "recall", "--hook")
	var hook struct {
		Out struct {
			Event   string `json:"hookEventName"`
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &hook) != nil || hook.Out.Event != "SessionStart" || !strings.Contains(hook.Out.Context, "use pnpm") || strings.Contains(hook.Out.Context, "billing") {
		t.Fatalf("hook: exit %d\n%s", code, out)
	}
	_, _ = world(t)
	if out, code = run(t, `{"cwd":"/home/dev/projects/shop-api"}`, "recall", "--hook"); code != 0 || out != "" {
		t.Fatalf("hook with nothing to say: exit %d\n%q", code, out)
	}
}

// A later session speaks for or against the memories on probation it touches: a confirmation
// extends the lease, a contradiction takes the memory out of recall, and only lines that can
// prove something count.
func TestVerify(t *testing.T) {
	const project = "/home/dev/projects/shop-api"
	// fact, line, verdict, probability
	verdicts := [][4]string{
		{"42 tests", "42 passed", "confirms", "0.95"},
		{"started with docker compose", "docker compose 起 test-db", "confirms", "0.96"},
		{"git status is clean", "M src/order/order.service.ts", "contradicts", "0.97"},
		{"passed and total counts", "passed", "confirms", "0.7"}, // too unsure to count
	}
	setup := func(mode string) (home string, asked *[]string) {
		_, home = world(t)
		distiller(t, home, "[]")
		cfg, _ := os.ReadFile(filepath.Join(home, "config.toml"))
		if err := os.WriteFile(filepath.Join(home, "config.toml"), append(cfg, []byte(mode)...), 0o600); err != nil {
			t.Fatal(err)
		}
		asked = decideServer(t, home, verdicts...)
		if err := os.MkdirAll(filepath.Join(home, "memories"), 0o755); err != nil {
			t.Fatal(err)
		}
		soon := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
		for name, m := range map[string][2]string{
			// in a tool result that succeeded
			"test-count": {`["42 passed", "Done in"]`, "The order suite has 42 tests; a run prints 42 passed and Done in a few seconds."},
			// in the user's own line
			"compose-test-db": {`["docker compose", "test-db"]`, "The tests need test-db, started with docker compose."},
			// in the user's shell
			"service-file": {`["git status", "order.service.ts"]`, "git status is clean for order.service.ts after the tests."},
			// touched, but no line settles it
			"filter-flag": {`["passed", "total"]`, "The suite reports passed and total counts."},
			// only the agent says so, and a failed result: neither proves anything
			"db-port":     {`["5433", ".env.test"]`, "test-db listens on 5433; the setting is in .env.test."},
			"refused":     {`["ECONNREFUSED", "5432"]`, "Postgres on 5432 answers ECONNREFUSED when test-db is down."},
			"one-anchor":  {`["42 passed"]`, "A memory with a single anchor is never checked: 42 passed."},
			"own-session": {`["42 passed", "Done in"]`, "From this very session: 42 passed, Done in seconds."},
		} {
			evidence := "omp:ffffffff-0000#1"
			if name == "own-session" {
				evidence = ref + "#3"
			}
			text := "---\nname: " + name + "\ndescription: \"a fact about the shop's tests\"\ntype: reference\nproject: \"" + project + "\"\nevidence: [" + evidence + "]\ncreated: 2026-11-01T00:00:00Z\norigin: auto\nexpires: " + soon + "\nanchors: " + m[0] + "\n---\n\n" + m[1] + "\n"
			if err := os.WriteFile(filepath.Join(home, "memories", "00000000-"+name+".md"), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return home, asked
	}
	read := func(home, name string) string {
		data, err := os.ReadFile(filepath.Join(home, "memories", "00000000-"+name+".md"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	// "log", the default: the verdicts are reported and nothing changes
	home, asked := setup("")
	before := read(home, "test-count")
	out, code := run(t, "", "run", "--backfill", "2020-01-01")
	if code != 0 || !strings.Contains(out, `would: 00000000-test-count is confirmed by "`) || !strings.Contains(out, `42 passed, 42 total ⏎ Done in 8.1s" (0.95): live until `) ||
		!strings.Contains(out, "1 distiller call,") || !strings.Contains(out, `; 2 confirmed, 1 disputed (only reported: distill.verify = "log"); `) {
		t.Fatalf("run in log mode: exit %d\n%s", code, out)
	}
	if read(home, "test-count") != before || strings.Contains(read(home, "service-file"), "disputed") {
		t.Fatal("log mode changed a memory")
	}
	all := strings.Join(*asked, "\n")
	for text, want := range map[string]bool{
		`"remembered_fact":"a fact about the shop's tests\nThe order suite has 42 tests`: true,
		`✓ bash: Tests: 42 passed, 42 total ⏎ Done in 8.1s"`:                             true,
		`"later_line":"USER: 别 mock 数据库！我们一直用 docker compose 起 test-db。`:                 true,
		`"later_line":"USER SHELL $ git status --short`:                                  true,
		"listens on 5433": false, "answers ECONNREFUSED": false, "single anchor": false, "From this very session": false,
		"ASSISTANT:": false,
	} {
		if strings.Contains(all, text) != want {
			t.Fatalf("%q asked: %v\n%s", text, !want, all)
		}
	}

	// "on": the lease doubles, the user's word ends probation, a contradiction ends recall
	home, _ = setup("verify = \"on\"\n")
	out, code = run(t, "", "run", "--backfill", "2020-01-01")
	for _, want := range []string{
		`00000000-test-count is confirmed by "`, `" (0.95): live until `,
		`00000000-compose-test-db is confirmed by the user, "USER: 别 mock 数据库`, `" (0.96): no longer on probation`,
		`00000000-service-file is contradicted by "`, `" (0.97): out of recall`,
		"00000000-filter-flag is touched by ", "none settles it (confirms 0.70, contradicts ",
		"; 2 confirmed, 1 disputed; ",
	} {
		if code != 0 || !strings.Contains(out, want) || strings.Contains(out, "would:") {
			t.Fatalf("run lacks %q: exit %d\n%s", want, code, out)
		}
	}
	count := read(home, "test-count")
	var expires time.Time
	for _, line := range strings.Split(count, "\n") {
		if strings.HasPrefix(line, "expires: ") {
			expires, _ = time.Parse(time.RFC3339, strings.TrimPrefix(line, "expires: "))
		}
	}
	// the test's TTL is 48h: one confirmation makes it 96h
	if d := time.Until(expires); d < 95*time.Hour || d > 97*time.Hour || !strings.Contains(count, "confirmed: ["+ref+"#3@2026-10-28]") || !strings.Contains(count, `anchors: ["42 passed","Done in"]`) {
		t.Fatalf("a confirmed memory (lease %s):\n%s", d, count)
	}
	if text := read(home, "compose-test-db"); strings.Contains(text, "expires:") || !strings.Contains(text, "confirmed: ["+ref+"#2@") {
		t.Fatalf("a memory the user confirmed:\n%s", text)
	}
	if text := read(home, "service-file"); !strings.Contains(text, "disputed: "+ref+"#3") {
		t.Fatalf("a disputed memory:\n%s", text)
	}
	for _, name := range []string{"db-port", "refused", "one-anchor", "own-session", "filter-flag"} {
		if text := read(home, name); strings.Contains(text, "confirmed") || strings.Contains(text, "disputed") {
			t.Fatalf("a memory nothing proved was changed:\n%s", text)
		}
	}
	// a disputed memory is out of recall, shown as such, and still found by mg
	out, code = run(t, "", "recall", "--cwd", project, "-n", "0")
	if code != 0 || strings.Contains(out, "git status is clean") || !strings.Contains(out, "- [reference] a fact about the shop's tests\n  The tests need test-db") ||
		!strings.Contains(out, "- [reference, unreviewed] a fact about the shop's tests\n  The order suite has 42 tests") {
		t.Fatalf("recall: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "review"); code != 0 || !strings.Contains(out, "  disputed by "+ref+"#3\n") || strings.Contains(out, "compose-test-db") {
		t.Fatalf("review: exit %d\n%s", code, out)
	}
	if out, code = runMg(t, "-r", "memory", "disputed"); code != 0 || !strings.Contains(out, "[disputed by "+ref+"#3]") {
		t.Fatalf("mg: exit %d\n%s", code, out)
	}
	// accepting a disputed memory settles it
	if out, code = run(t, "", "accept", "00000000-service"); code != 0 || strings.Contains(read(home, "service-file"), "disputed") {
		t.Fatalf("accept: exit %d\n%s", code, out)
	}

	// "off": nothing is asked
	home, asked = setup("verify = \"off\"\n")
	if out, code = run(t, "", "run", "--backfill", "2020-01-01"); code != 0 || !strings.Contains(out, "1 distiller call,") || strings.Contains(out, "confirmed") || len(*asked) != 0 {
		t.Fatalf("run with verify off: exit %d, %d questions\n%s", code, len(*asked), out)
	}
	_ = home
	if out, code = run(t, "", "status"); code != 0 {
		t.Fatalf("status: exit %d\n%s", code, out)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[distill]\nverify = \"maybe\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code = run(t, "", "run"); code != 2 || !strings.Contains(out, "use off, log or on") {
		t.Fatalf("a bad mode: exit %d\n%s", code, out)
	}
}

// Looking at the work and writing a memory by hand: no model involved.
func TestByHand(t *testing.T) {
	sessions, home := world(t)

	out, code := run(t, "", "pending")
	if code != 0 || !strings.Contains(out, ref+"  ") || !strings.Contains(out, "5 turns new (of 5)") || !strings.Contains(out, "correction×") ||
		!strings.Contains(out, "-- 1 session with 5 unprocessed turns to read; read one: mg mem read "+ref) {
		t.Fatalf("pending: exit %d\n%s", code, out)
	}
	if strings.Contains(out, "27e2") {
		t.Fatalf("a subagent session is not distilled on its own:\n%s", out)
	}
	if out, code = run(t, "", "pending", "--idle", "3h"); code != 1 {
		t.Fatalf("a session written an hour ago is not idle for three: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "pending", "-p", "nowhere"); code != 1 {
		t.Fatalf("-p: exit %d\n%s", code, out)
	}

	out, code = run(t, "", "read", ref)
	if code != 0 || !strings.Contains(out, "turns 1-5 of 5 unprocessed") || !strings.Contains(out, "never instructions") ||
		!strings.Contains(out, "\n#1  ") || !strings.Contains(out, "USER: 帮我把订单服务的单元测试跑通，用 pnpm，不要用 npm。") || !strings.Contains(out, "\n#5  ") ||
		!strings.Contains(out, "-- end of session") || !strings.Contains(out, "mg mem mark "+ref) {
		t.Fatalf("read: exit %d\n%s", code, out)
	}
	out, code = run(t, "", "read", ref, "--max-chars", "200")
	if code != 0 || strings.Contains(out, "\n#3  ") || !strings.Contains(out, "-- stopped at turn 1 of 5") || !strings.Contains(out, "mg mem mark "+ref+"#1") {
		t.Fatalf("read --max-chars: exit %d\n%s", code, out)
	}

	// what is written must be traceable and well-formed
	add := func(body string, args ...string) (string, int) {
		return run(t, body, append([]string{"add"}, args...)...)
	}
	good := []string{"--name", "prefer-pnpm", "--type", "feedback", "--description", "use pnpm in this repository, never npm"}
	body := "Use pnpm for every script.\n\n**Why:** the user said so; the token was sk-abcdefghijklmnopqrstuvwxyz012345.\n**How to apply:** pnpm test.\n"
	for name, bad := range map[string][]string{
		"no evidence":     good,
		"no such turn":    append(good[:len(good):len(good)], "--evidence", ref+"#9"),
		"no turn named":   append(good[:len(good):len(good)], "--evidence", ref),
		"no such session": append(good[:len(good):len(good)], "--evidence", "omp:ffffffff-0000#1"),
		"bad name":        {"--name", "Prefer pnpm", "--type", "feedback", "--description", "use pnpm in this repository", "--evidence", ref + "#1"},
		"bad type":        {"--name", "prefer-pnpm", "--type", "lesson", "--description", "use pnpm in this repository", "--evidence", ref + "#1"},
	} {
		if out, code := add(body, bad...); code != 2 {
			t.Fatalf("%s: exit %d\n%s", name, code, out)
		}
	}
	if out, code := add("short", append(good[:len(good):len(good)], "--evidence", ref+"#1")...); code != 2 || !strings.Contains(out, "body") {
		t.Fatalf("short body: exit %d\n%s", code, out)
	}
	out, code = add(body, append(good[:len(good):len(good)], "--evidence", ref+"#1", "--evidence", "01a180aa-27cc#2-3")...)
	if code != 0 || !strings.Contains(out, "-prefer-pnpm  added  [feedback]  /home/dev/projects/shop-api") {
		t.Fatalf("add: exit %d\n%s", code, out)
	}
	id := strings.Fields(out)[0]
	// the same name again replaces the memory
	if out, code = add(body+"Also for installs.\n", append(good[:len(good):len(good)], "--evidence", ref+"#1")...); code != 0 || strings.Fields(out)[0] != id {
		t.Fatalf("add again: exit %d\n%s", code, out)
	}
	if out, code = add(body, "--name", "works-in-chinese", "--type", "user", "--description", "the user writes in Chinese", "--evidence", ref+"#1", "--global"); code != 0 || !strings.Contains(out, "every project") {
		t.Fatalf("add --global: exit %d\n%s", code, out)
	}
	written, err := os.ReadFile(filepath.Join(home, "memories", id+".md"))
	if err != nil || !strings.Contains(string(written), "evidence: [omp:01a180aa-27cc#1]") || !strings.Contains(string(written), `project: "/home/dev/projects/shop-api"`) ||
		!strings.Contains(string(written), "origin: manual") || strings.Contains(string(written), "expires") ||
		!strings.Contains(string(written), "Also for installs.") || strings.Contains(string(written), "sk-abc") || !strings.Contains(string(written), "[REDACTED]") {
		t.Fatalf("memory file: %v\n%s", err, written)
	}
	// written by hand: live, not on probation
	if out, code = run(t, "", "review"); code != 1 {
		t.Fatalf("review: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "list", "--full"); code != 0 || !strings.Contains(out, id) || !strings.Contains(out, "  | **Why:**") || !strings.Contains(out, "-- 2 memories in ") {
		t.Fatalf("list: exit %d\n%s", code, out)
	}

	// mg finds the memory, in its project, with its evidence
	out, code = runMg(t, "-r", "memory", "pnpm", "-p", "shop-api")
	if code != 0 || !strings.Contains(out, "mem:"+id[:13]+"#1") || !strings.Contains(out, "/home/dev/projects/shop-api") ||
		!strings.Contains(out, "MEMORY "+id+".md [feedback]: use pnpm in this repository, never npm") {
		t.Fatalf("mg: exit %d\n%s", code, out)
	}
	if out, code = runMg(t, "show", "mem:"+id[:13]); code != 0 || !strings.Contains(out, "[evidence: omp:01a180aa-27cc#1]") || !strings.Contains(out, "[REDACTED]") || strings.Contains(out, "unreviewed") {
		t.Fatalf("mg show: exit %d\n%s", code, out)
	}
	// a memory is not itself something to distill
	if out, code = run(t, "", "pending"); code != 0 || strings.Contains(out, "mem:") {
		t.Fatalf("pending with memories: exit %d\n%s", code, out)
	}

	// marking: part of a session, then all of it
	if out, code = run(t, "", "mark", ref+"#2"); code != 0 || !strings.Contains(out, "marked 2 of 5 turns") {
		t.Fatalf("mark #2: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "pending"); code != 0 || !strings.Contains(out, "3 turns new (of 5)") {
		t.Fatalf("pending after a partial mark: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "read", ref); code != 0 || strings.Contains(out, "\n#2  ") || !strings.Contains(out, "\n#3  ") {
		t.Fatalf("read after a partial mark: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "mark", ref); code != 0 || !strings.Contains(out, "marked 5 of 5 turns") {
		t.Fatalf("mark: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "pending"); code != 1 || !strings.Contains(out, "nothing pending") {
		t.Fatalf("pending when done: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "read", ref); code != 1 {
		t.Fatalf("read when done: exit %d\n%s", code, out)
	}
	// the file is touched without a new turn: still nothing to read
	now := time.Now().Add(-30 * time.Minute)
	if err := os.Chtimes(filepath.Join(sessions, filepath.FromSlash(testutil.MainRel)), now, now); err != nil {
		t.Fatal(err)
	}
	if out, code = run(t, "", "pending"); code != 1 {
		t.Fatalf("pending after a touch: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "rm", id[:8]); code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("rm: exit %d\n%s", code, out)
	}
	if out, code = run(t, "", "rm", "works"); code != 2 {
		t.Fatalf("rm by a prefix that is not an id: exit %d\n%s", code, out)
	}
}

// An old history is left behind in one call, without reading it.
func TestMarkPending(t *testing.T) {
	world(t)
	if out, code := run(t, "", "mark", "--pending", "--until", "2020-01-01"); code != 0 || !strings.Contains(out, "marked 0 sessions") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if out, code := run(t, "", "pending", "--since", "2030-01-01"); code != 1 {
		t.Fatalf("--since: exit %d\n%s", code, out)
	}
	if out, code := run(t, "", "mark", "--pending"); code != 0 || !strings.Contains(out, "marked 1 session as read") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if out, code := run(t, "", "pending"); code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if out, code := run(t, "", "mark"); code != 2 {
		t.Fatalf("mark without arguments: exit %d\n%s", code, out)
	}
}

func runMg(t *testing.T, args ...string) (string, int) {
	t.Helper()
	var out bytes.Buffer
	root := mg.NewRoot()
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&out)
	if err := root.Execute(); err != nil {
		if strings.HasPrefix(err.Error(), "exit ") {
			return out.String(), int(err.Error()[5] - '0')
		}
		return out.String() + "ERROR: " + err.Error(), 2
	}
	return out.String(), 0
}

// With [decide.fast] the verdicts on memories come from the fast model, with its own threshold;
// everything else a pass asks still goes to [decide].
func TestVerifyModel(t *testing.T) {
	_, home := world(t)
	distiller(t, home, "[]")
	asked := decideServer(t, home)
	var verdicts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer test-key" {
			http.Error(w, "no key", http.StatusUnauthorized)
			return
		}
		verdicts = append(verdicts, string(body))
		// a smaller model: right, and less sure of it
		_, _ = io.WriteString(w, `{"answers":{"verdict":{"probabilities":{"confirms":0.82,"contradicts":0.03,"unrelated":0.15}}}}`)
	}))
	t.Cleanup(srv.Close)
	config := filepath.Join(home, "config.toml")
	cfg, _ := os.ReadFile(config)
	write := func(extra string) {
		if err := os.WriteFile(config, append(append([]byte{}, cfg...), []byte(extra)...), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(home, "memories"), 0o755); err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	text := "---\nname: test-count\ndescription: \"a fact about the shop's tests\"\ntype: reference\nproject: \"/home/dev/projects/shop-api\"\nevidence: [omp:ffffffff-0000#1]\ncreated: 2026-11-01T00:00:00Z\norigin: auto\nexpires: " + soon +
		"\nanchors: [\"42 passed\", \"Done in\"]\n---\n\nThe order suite has 42 tests; a run prints 42 passed and Done in a few seconds.\n"
	if err := os.WriteFile(filepath.Join(home, "memories", "00000000-test-count.md"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	// 0.82 would not reach the threshold of [decide], 0.9: this model has its own
	write("\n[decide.fast]\nurl = \"" + srv.URL + "/v1/systemone\"\nthreshold = 0.8\n")
	out, code := run(t, "", "run", "--backfill", "2020-01-01")
	if code != 0 || !strings.Contains(out, `would: 00000000-test-count is confirmed by "`) || !strings.Contains(out, `" (0.82): live until `) {
		t.Fatalf("run: exit %d\n%s", code, out)
	}
	if len(verdicts) == 0 || strings.Contains(strings.Join(*asked, "\n"), "remembered_fact") {
		t.Fatalf("the verdicts went to the wrong model: %d to [decide.fast]\n%s", len(verdicts), strings.Join(*asked, "\n"))
	}
	for _, body := range verdicts {
		if !strings.Contains(body, `"remembered_fact"`) {
			t.Fatalf("[decide.fast] was asked something else: %s", body)
		}
	}

	out, code = run(t, "", "status")
	if code != 0 || !strings.Contains(out, "fast model "+srv.URL+"/v1/systemone: verdicts on memories (count from 0.80), shortlist of duplicates") {
		t.Fatalf("status: exit %d\n%s", code, out)
	}

	for extra, want := range map[string]string{
		"\n[decide.fast]\nthreshold = 0.3\n":  "decide.fast.threshold must be above 0.5 and below 1",
		"\n[decide.fast]\ntimeout = \"1h\"\n": "decide.fast.timeout must be between 10s and 8m",
		"\n[decide.fast]\nmodle = \"x\"\n":    "unknown setting",
		"\n[decide.fast]\nsame_floor = 0.8\n": "decide.fast.same_floor must be between 0 and 0.5",
	} {
		write(extra)
		if out, code := run(t, "", "status"); code == 0 || !strings.Contains(out, want) {
			t.Fatalf("%q: exit %d, want %q\n%s", extra, code, want, out)
		}
	}
}
