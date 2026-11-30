package distill

import (
	"context"
	_ "embed"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/veritas501/mem-grep/internal/ir"
	"github.com/veritas501/mem-grep/internal/util"
)

// Verification keeps the memories on probation honest. Such a memory rests on what an agent or a
// tool wrote; it is a lease, never a possession: it runs out unless later sessions show the fact
// still holds, and it ends at once when one shows it does not.
//
//  1. Touch (no model): the distiller gave the memory anchors, strings copied from its text
//     ("5433", ".env.test"). A later session of the same project touches the memory when at
//     least two of them occur in lines that can prove something: a tool result that did not
//     fail, a tool call whose results did not fail, the user's own line, the user's shell.
//  2. Verdict (the distiller): confirms, contradicts or unrelated, with the line and the words
//     in it that show it.
//  3. Check (no model): the words must be in that line. Then a confirmation doubles the lease
//     (TTL, 2×, 4×, at most 6×), once a day at most; a contradiction takes the memory out of
//     recall. A confirmation by the user's own line makes the memory trusted, as for any memory.
//
// An agent's statement proves nothing here: that is where these memories come from.

//go:embed verify.md
var verifyPrompt string

// Verify modes (distill.verify in the settings).
const (
	VerifyOff = "off"
	VerifyLog = "log" // judge and report, change nothing: for watching how well the verdicts hold
	VerifyOn  = "on"
)

const (
	maxLeaseFactor = 6
	touchLines     = 6
)

// check is one memory a session touches, with the lines to judge it by.
type check struct {
	memory Memory
	// lines are the lines shown, by id ("turn.line"); order keeps them as they occurred.
	lines map[string]ir.Line
	order []string
}

// succeeded reports whether a tool result is not a failure.
func succeeded(l ir.Line) bool {
	return (l.Success == nil || *l.Success) && !strings.HasPrefix(strings.TrimSpace(l.Text), "✗")
}

// proving marks the lines of a turn that can show that a fact holds: the user's own line, the
// user's shell, a tool result that did not fail, and a tool call whose results did not fail (a
// command that worked shows the command is right). A run of calls followed by their results is
// judged as one: with parallel calls there is no telling which result belongs to which call.
// What the agent says proves nothing.
func proving(lines []ir.Line) []bool {
	out := make([]bool, len(lines))
	for i := 0; i < len(lines); {
		switch lines[i].Role {
		case ir.RoleUser, ir.RoleShell:
			out[i] = true
			i++
		case ir.RoleTool, ir.RoleResult:
			start, results, ok := i, 0, true
			for ; i < len(lines) && lines[i].Role == ir.RoleTool; i++ {
			}
			for ; i < len(lines) && lines[i].Role == ir.RoleResult; i++ {
				results++
				ok = ok && succeeded(lines[i])
			}
			for k := start; k < i; k++ {
				out[k] = results > 0 && (ok || (lines[k].Role == ir.RoleResult && succeeded(lines[k])))
			}
		default:
			i++
		}
	}
	return out
}

// sessionOf is the session part of a turn reference ("omp:01a180aa-27cc#3" → "omp:01a180aa-27cc").
func sessionOf(ref string) string {
	if i := strings.IndexAny(ref, "#@"); i >= 0 {
		return ref[:i]
	}
	return ref
}

// touched finds the memories on probation that the unread turns of a session touch.
func touched(p Pending, known []Memory, now time.Time) []check {
	ref := p.Info.Ref()
	var out []check
	for _, m := range known {
		if !m.Unreviewed() || m.Expired(now) || m.Disputed != "" || len(m.Anchors) < 2 || m.Project == "" || !within(p.Info.Cwd, m.Project) {
			continue
		}
		own := false // the session a memory came from, or one that already spoke, says nothing new
		for _, e := range append(append([]string{}, m.Evidence...), m.Confirmed...) {
			own = own || sessionOf(e) == ref
		}
		if own {
			continue
		}
		type hit struct {
			id      string
			line    ir.Line
			anchors int
		}
		var hits []hit
		found := map[string]bool{}
		for _, t := range p.Turns[p.Done:] {
			can := proving(t.Lines)
			for k, line := range t.Lines {
				if !can[k] {
					continue
				}
				n := 0
				for _, a := range m.Anchors {
					if strings.Contains(line.Text, a) {
						found[a] = true
						n++
					}
				}
				if n > 0 {
					hits = append(hits, hit{id: fmt.Sprintf("%d.%d", t.Index, k+1), line: line, anchors: n})
				}
			}
		}
		if len(found) < 2 {
			continue
		}
		// the lines that say most, in the order they occurred
		keep := append([]hit{}, hits...)
		sort.SliceStable(keep, func(i, j int) bool { return keep[i].anchors > keep[j].anchors })
		if len(keep) > touchLines {
			keep = keep[:touchLines]
		}
		kept := map[string]bool{}
		for _, h := range keep {
			kept[h.id] = true
		}
		c := check{memory: m, lines: map[string]ir.Line{}}
		for _, h := range hits {
			if kept[h.id] {
				c.lines[h.id] = h.line
				c.order = append(c.order, h.id)
			}
		}
		out = append(out, c)
	}
	return out
}

// shown is a line as the distiller sees it.
func shown(l ir.Line) string {
	return strings.ReplaceAll(util.TruncateMiddle(util.Redact(l.Text), 800), "\n", " ⏎ ")
}

func verifyUserPrompt(p Pending, checks []check) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Project directory: %s\nLater session: %s\n", p.Info.Cwd, p.Info.Ref())
	for _, c := range checks {
		fmt.Fprintf(&b, "\nMEMORY %s: %s\n%s\nLines of the later session:\n", c.memory.Name, c.memory.Description, c.memory.Body)
		for _, id := range c.order {
			fmt.Fprintf(&b, "[%s] %s\n", id, shown(c.lines[id]))
		}
	}
	return b.String()
}

// verdict is the distiller's answer for one memory.
type verdict struct {
	Memory  string `json:"memory"`
	Verdict string `json:"verdict"`
	Line    string `json:"line"`
	Quote   string `json:"quote"`
}

// lease is how long a memory on probation lives after its n-th confirmation.
func lease(ttl time.Duration, n int) time.Duration {
	d := ttl
	for i := 0; i < n && d < maxLeaseFactor*ttl; i++ {
		d *= 2
	}
	return min(d, maxLeaseFactor*ttl)
}

// dayOf is the day part of a confirmation ("omp:id#7@2026-11-09" → "2026-11-09").
func dayOf(confirmation string) string {
	if i := strings.LastIndex(confirmation, "@"); i >= 0 {
		return confirmation[i+1:]
	}
	return ""
}

// verify asks the distiller about the memories a session touches and applies what holds up.
// The caller counts the call. It returns how many memories were confirmed and disputed.
func verify(ctx context.Context, p Pending, checks []check, store Store, set Settings, opt PassOptions, logf func(string, ...any)) (confirmed, disputed int, err error) {
	answer, err := opt.Distill(ctx, verifyPrompt, verifyUserPrompt(p, checks))
	if err != nil {
		return 0, 0, err
	}
	verdicts, err := parseArray[verdict](answer)
	if err != nil {
		return 0, 0, err
	}
	dry := ""
	if set.Distill.Verify != VerifyOn {
		dry = "would: "
	}
	byName := map[string]check{}
	for _, c := range checks {
		byName[c.memory.Name] = c
	}
	done := map[string]bool{}
	ref := p.Info.Ref()
	for _, v := range verdicts {
		c, asked := byName[v.Memory]
		if !asked || done[v.Memory] || (v.Verdict != "confirms" && v.Verdict != "contradicts") {
			continue
		}
		id := evidenceIDRe.FindString(v.Line)
		line, ok := c.lines[id]
		quote := strings.TrimSpace(v.Quote)
		if !ok || len([]rune(quote)) < 2 || !strings.Contains(shown(line), quote) {
			logf("%s  ignored a verdict on %s: its quote is not in the line it names", ref, c.memory.ID)
			continue
		}
		done[v.Memory] = true
		m := c.memory
		turn := strings.SplitN(id, ".", 2)[0]
		day := opt.Now.UTC().Format("2006-01-02")
		if t, ok := util.ParseTime(line.TS); ok {
			day = t.UTC().Format("2006-01-02")
		}
		quoted := util.Truncate(quote, 80)
		switch {
		case v.Verdict == "contradicts":
			m.Disputed = ref + "#" + turn
			disputed++
			logf("%s  %s%s is contradicted by %q: out of recall", ref, dry, m.ID, quoted)
		case line.Role == ir.RoleUser:
			// the user's own word: no longer on probation
			m.Confirmed = append(m.Confirmed, ref+"#"+turn+"@"+day)
			m.Expires = ""
			confirmed++
			logf("%s  %s%s is confirmed by the user (%q): no longer on probation", ref, dry, m.ID, quoted)
		case len(m.Confirmed) > 0 && dayOf(m.Confirmed[len(m.Confirmed)-1]) == day:
			logf("%s  %s is confirmed again on %s: counted once a day", ref, m.ID, day)
			continue
		default:
			m.Confirmed = append(m.Confirmed, ref+"#"+turn+"@"+day)
			m.Expires = opt.Now.Add(lease(time.Duration(set.Distill.TTL), len(m.Confirmed))).UTC().Format(time.RFC3339)
			confirmed++
			logf("%s  %s%s is confirmed by %q: live until %s", ref, dry, m.ID, quoted, localDay(m.Expires))
		}
		if dry == "" {
			if err := store.Put(m); err != nil {
				return confirmed, disputed, err
			}
		}
	}
	return confirmed, disputed, nil
}
