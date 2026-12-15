package distill

import (
	"context"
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
//  2. Verdict (the decision model, decide.go): for each of those lines, the probability that
//     it confirms the memory, contradicts it, or is unrelated.
//  3. Apply (no model): a verdict counts from decide.threshold on, and a contradiction goes
//     before a confirmation. A confirmation doubles the lease (TTL, 2×, 4×, at most 6×), once a
//     day at most; a contradiction takes the memory out of recall. A confirmation by the user's
//     own line makes the memory trusted, as for any memory.
//
// Without a decision model in the settings nothing is verified.
//
// An agent's statement proves nothing here: that is where these memories come from.

// Verify modes (distill.verify in the settings).
const (
	VerifyOff = "off"
	VerifyLog = "log" // judge and report, change nothing: for watching how well the verdicts hold
	VerifyOn  = "on"
)

const (
	maxLeaseFactor = 6
	touchLines     = 6
	// graduateConfirmations is how many distinct-day confirmations from independent sessions turn
	// a project fact out of probation automatically, so active memories need no manual review.
	graduateConfirmations = 3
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

// shown is a line as the decision model sees it.
func shown(l ir.Line) string {
	return strings.ReplaceAll(util.TruncateMiddle(util.Redact(l.Text), 800), "\n", " ⏎ ")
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

// hasDay reports whether confirmations already include day.
func hasDay(confirmations []string, day string) bool {
	for _, c := range confirmations {
		if dayOf(c) == day {
			return true
		}
	}
	return false
}

// turnContext builds a compact context snippet of the turn containing id ("turn.line"), keeping
// only user, shell, tool-call and tool-result lines (never assistant prose) around the hit line.
func turnContext(p Pending, id string) string {
	var turnIdx, lineIdx int
	if _, err := fmt.Sscanf(id, "%d.%d", &turnIdx, &lineIdx); err != nil || turnIdx < 1 || turnIdx > len(p.Turns) {
		return ""
	}
	t := p.Turns[turnIdx-1]
	target := lineIdx - 1
	var b strings.Builder
	included := map[int]bool{}
	add := func(i int) {
		if i < 0 || i >= len(t.Lines) || included[i] {
			return
		}
		l := t.Lines[i]
		if l.Role == ir.RoleAssistant || l.Role == ir.RoleMemory {
			return
		}
		included[i] = true
		prefix := "  "
		if i == target {
			prefix = "> "
		}
		fmt.Fprintf(&b, "%s%s\n", prefix, util.TruncateMiddle(shown(l), 400))
	}
	// Include the user's request at the start of the turn, then the window around the hit line.
	for i, l := range t.Lines {
		if l.Role == ir.RoleUser {
			add(i)
			break
		}
	}
	for i := max(0, target-3); i <= min(len(t.Lines)-1, target+3); i++ {
		add(i)
	}
	return util.Truncate(strings.TrimSpace(b.String()), 2400)
}

// verify asks the decision model about the memories a session touches, line by line, and
// applies what holds up. Suspected contradictions are double-checked by confirmDecide (the main
// model when [decide.fast] is configured) with the surrounding turn context at decide.threshold
// so transient actions do not kill valid memories. Project facts confirmed on at least
// graduateConfirmations distinct days graduate out of probation automatically.
func verify(ctx context.Context, p Pending, checks []check, store Store, set Settings, decide, confirmDecide Decider, now time.Time, logf func(string, ...any)) (confirmed, disputed, asked int, err error) {
	dry := ""
	if set.Distill.Verify != VerifyOn {
		dry = "would: "
	}
	if confirmDecide == nil {
		confirmDecide = decide
	}
	ref := p.Info.Ref()
	threshold := set.Decide.ForFast().Threshold
	contradictThreshold := set.Decide.Threshold
	for _, c := range checks {
		m := c.memory
		// the strongest line for each verdict
		best := map[string]string{}
		top := map[string]float64{}
		for _, id := range c.order {
			probs, err := judge(ctx, decide, m, shown(c.lines[id]))
			asked++
			if err != nil {
				return confirmed, disputed, asked, err
			}
			for _, v := range []string{confirms, contradicts} {
				if probs[v] > top[v] {
					top[v], best[v] = probs[v], id
				}
			}
		}
		verdict := unrelated
		verdictProb := 0.0
		if top[contradicts] >= threshold {
			id := best[contradicts]
			line := c.lines[id]
			p2, cerr := judgeContradiction(ctx, confirmDecide, m, shown(line), turnContext(p, id))
			asked++
			if cerr != nil {
				if ctx.Err() != nil {
					return confirmed, disputed, asked, ctx.Err()
				}
				logf("%s  contradiction check for %s failed, keeping memory: %v", ref, m.ID, cerr)
			} else if p2 >= contradictThreshold {
				verdict, verdictProb = contradicts, p2
			} else {
				logf("%s  %s suspected contradiction rejected with turn context (%.2f -> %.2f)", ref, m.ID, top[contradicts], p2)
			}
		}
		if verdict == unrelated && top[confirms] >= threshold {
			verdict, verdictProb = confirms, top[confirms]
		}
		if verdict == unrelated {
			logf("%s  %s is touched by %d lines, none settles it (confirms %.2f, contradicts %.2f)", ref, m.ID, len(c.order), top[confirms], top[contradicts])
			continue
		}
		id := best[verdict]
		line := c.lines[id]
		turn := strings.SplitN(id, ".", 2)[0]
		day := now.UTC().Format("2006-01-02")
		if t, ok := util.ParseTime(line.TS); ok {
			day = t.UTC().Format("2006-01-02")
		}
		by := fmt.Sprintf("%q (%.2f)", util.Truncate(shown(line), 80), verdictProb)
		switch {
		case verdict == contradicts:
			m.Disputed = ref + "#" + turn
			disputed++
			logf("%s  %s%s is contradicted by %s: out of recall", ref, dry, m.ID, by)
		case line.Role == ir.RoleUser:
			// the user's own word: no longer on probation
			m.Confirmed = append(m.Confirmed, ref+"#"+turn+"@"+day)
			m.Expires = ""
			confirmed++
			logf("%s  %s%s is confirmed by the user, %s: no longer on probation", ref, dry, m.ID, by)
		case hasDay(m.Confirmed, day):
			logf("%s  %s is confirmed again on %s: counted once a day", ref, m.ID, day)
			continue
		default:
			m.Confirmed = append(m.Confirmed, ref+"#"+turn+"@"+day)
			confirmed++
			if len(m.Confirmed) >= graduateConfirmations && m.Project != "" && (m.Type == "project" || m.Type == "reference") {
				m.Expires = ""
				logf("%s  %s%s is confirmed by %s (%d days): graduated from probation", ref, dry, m.ID, by, len(m.Confirmed))
			} else {
				m.Expires = now.Add(lease(time.Duration(set.Distill.TTL), len(m.Confirmed))).UTC().Format(time.RFC3339)
				logf("%s  %s%s is confirmed by %s: live until %s", ref, dry, m.ID, by, localDay(m.Expires))
			}
		}
		if dry == "" {
			if err := store.Put(m); err != nil {
				return confirmed, disputed, asked, err
			}
		}
	}
	return confirmed, disputed, asked, nil
}
