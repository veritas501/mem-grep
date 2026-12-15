package distill

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/veritas501/mem-grep/internal/util"
)

// Recall is how memories reach a new session: only those of every project and of the project
// the session is in. A memory of another project never shows — a rule of one repository applied
// in another is worse than no memory.
//
// A memory belongs to the session's project when the session's directory is the memory's
// directory or inside it, when both are in the same git checkout, or when both checkouts have
// the same remote (a second clone, a worktree).

// GitRoot returns the top directory of the git checkout dir is in, or "".
func GitRoot(dir string) string {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		if d == filepath.Dir(d) {
			return ""
		}
	}
}

var (
	remoteSectionRe = regexp.MustCompile(`^\s*\[\s*remote\s+"origin"\s*\]\s*$`)
	sectionRe       = regexp.MustCompile(`^\s*\[`)
	urlLineRe       = regexp.MustCompile(`^\s*url\s*=\s*(\S+)\s*$`)
	scpURLRe        = regexp.MustCompile(`^[\w.-]+@([\w.-]+):(.+)$`)
)

// Repo names the repository a directory belongs to by its origin remote, in a form that is the
// same for every way of writing the URL ("github.com/dev/shop"); "" when there is none. It reads
// the checkout's config file and starts no process.
func Repo(dir string) string {
	root := GitRoot(dir)
	if root == "" {
		return ""
	}
	gitDir := filepath.Join(root, ".git")
	if st, err := os.Stat(gitDir); err == nil && !st.IsDir() {
		// a worktree or submodule: .git is a file that points at the real directory
		data, _ := os.ReadFile(gitDir)
		target := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(data)), "gitdir:"))
		if !filepath.IsAbs(target) {
			target = filepath.Join(root, target)
		}
		gitDir = target
		if common, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
			c := strings.TrimSpace(string(common))
			if !filepath.IsAbs(c) {
				c = filepath.Join(gitDir, c)
			}
			gitDir = c
		}
	}
	data, err := os.ReadFile(filepath.Join(gitDir, "config"))
	if err != nil {
		return ""
	}
	inOrigin := false
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case remoteSectionRe.MatchString(line):
			inOrigin = true
		case sectionRe.MatchString(line):
			inOrigin = false
		case inOrigin:
			if m := urlLineRe.FindStringSubmatch(line); m != nil {
				return normalRepo(m[1])
			}
		}
	}
	return ""
}

// normalRepo reduces a remote URL to host/path.
func normalRepo(url string) string {
	if m := scpURLRe.FindStringSubmatch(url); m != nil && !strings.Contains(url, "://") {
		url = m[1] + "/" + m[2]
	} else if i := strings.Index(url, "://"); i >= 0 {
		url = url[i+3:]
		if at := strings.LastIndex(strings.SplitN(url, "/", 2)[0], "@"); at >= 0 {
			url = url[at+1:]
		}
	} else {
		return "" // a local path names no repository others share
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(url, "/"), ".git"))
}

// within reports whether dir is root or inside it.
func within(dir, root string) bool {
	dir, root = filepath.ToSlash(filepath.Clean(dir)), filepath.ToSlash(filepath.Clean(root))
	return dir == root || strings.HasPrefix(dir, strings.TrimSuffix(root, "/")+"/")
}

// RecallOptions say which session asks.
type RecallOptions struct {
	Cwd string
	// Task, with Decide or Fast, picks the memories by what the session is about to do.
	Task   string
	Decide Decider
	// Fast is the faster decision model ([decide.fast]), preferred for task relevance when set.
	Fast Decider
	// Threshold is the probability from which a fact counts as mattering for the task: 0.5, the
	// model's own yes. Leaving a fact out costs little, and nothing is lost: mg still finds it.
	Threshold float64
	Limit     int
	Now       time.Time
}

// splitCap divides total slots between two buckets of lengths aLen and bLen, aiming to give the
// first at most aCap when the second has items too, and spilling unused slots either way.
func splitCap(total, aLen, bLen, aCap int) (int, int) {
	if total <= 0 {
		return aLen, bLen
	}
	bCap := total - aCap
	if bLen < bCap {
		aCap += bCap - bLen
		bCap = bLen
	}
	if aLen < aCap {
		bCap += aCap - aLen
		aCap = aLen
	}
	return min(aLen, aCap), min(bLen, bCap)
}

// Recall returns the memories for a session in Cwd, balancing global habits with this project's
// rules and facts so a large global store never crowds out project memories. Without a task,
// rules come before facts and trusted before unreviewed, newer before older. With a task and a
// decision model, the rules keep their share and the rest goes to facts that matter for the task,
// likeliest first. warn is set when the decision model failed and the usual order was used.
func Recall(ctx context.Context, store Store, opt RecallOptions) (out []Memory, warn error, err error) {
	all, err := List(store.MemoryDir())
	if err != nil {
		return nil, nil, err
	}
	root, repo := GitRoot(opt.Cwd), Repo(opt.Cwd)
	var projRules, projFacts, globRules, globFacts []Memory
	for _, m := range all {
		if (m.Unreviewed() && m.Expired(opt.Now)) || (m.Disputed != "" && !m.Reviewed) {
			continue
		}
		switch {
		case m.Project == "":
			if habit(m) {
				globRules = append(globRules, m)
			} else {
				globFacts = append(globFacts, m)
			}
		case within(opt.Cwd, m.Project) || (root != "" && within(m.Project, root)) || (repo != "" && m.Repo == repo):
			if habit(m) {
				projRules = append(projRules, m)
			} else {
				projFacts = append(projFacts, m)
			}
		}
	}
	sortBucket := func(ms []Memory) {
		sort.SliceStable(ms, func(i, j int) bool {
			ti, tj := trusted(ms[i]), trusted(ms[j])
			if ti != tj {
				return ti
			}
			return ms[i].Created > ms[j].Created
		})
	}
	sortBucket(projRules)
	sortBucket(projFacts)
	sortBucket(globRules)
	sortBucket(globFacts)

	if opt.Task != "" && (opt.Decide != nil || opt.Fast != nil) {
		facts := make([]Memory, 0, len(projFacts)+len(globFacts))
		facts = append(facts, projFacts...)
		facts = append(facts, globFacts...)
		if probs, derr := relevance(ctx, opt.Decide, opt.Fast, opt.Task, facts); derr != nil {
			warn = derr
		} else {
			order := make([]int, 0, len(facts))
			for i := range facts {
				if probs[i] >= opt.Threshold {
					order = append(order, i)
				}
			}
			sort.SliceStable(order, func(i, j int) bool { return probs[order[i]] > probs[order[j]] })
			picked := make([]Memory, len(order))
			for i, idx := range order {
				picked[i] = facts[idx]
			}
			// Reserve at least half the slots for task-relevant facts when any matched, spilling
			// unused slots back to rules.
			takeRules, takeFacts := splitCap(opt.Limit, len(globRules)+len(projRules), len(picked), opt.Limit/2)
			takeGR, takePR := splitCap(takeRules, len(globRules), len(projRules), takeRules/2)
			out = make([]Memory, 0, takeGR+takePR+takeFacts)
			out = append(out, globRules[:takeGR]...)
			out = append(out, projRules[:takePR]...)
			out = append(out, picked[:takeFacts]...)
			return out, nil, nil
		}
	}

	// Without a task (or when the decision model failed): give this project the majority of slots
	// (about two thirds) and within the project leave room for facts alongside feedback rules.
	takeGlob, takeProj := splitCap(opt.Limit, len(globRules)+len(globFacts), len(projRules)+len(projFacts), opt.Limit/3)
	takePR, takePF := splitCap(takeProj, len(projRules), len(projFacts), (takeProj+1)/2)
	takeGR := min(len(globRules), takeGlob)
	takeGF := min(len(globFacts), takeGlob-takeGR)
	out = make([]Memory, 0, takeGR+takeGF+takePR+takePF)
	out = append(out, globRules[:takeGR]...)
	out = append(out, globFacts[:takeGF]...)
	out = append(out, projRules[:takePR]...)
	out = append(out, projFacts[:takePF]...)
	return out, warn, nil
}

func shortID(id string) string {
	if i := strings.IndexByte(id, '-'); i > 0 {
		return id[:i]
	}
	return id
}

func formatRecallEntry(m Memory) string {
	var e strings.Builder
	tag := m.Type
	if m.Unreviewed() {
		tag += ", unreviewed"
	}
	fmt.Fprintf(&e, "- [%s] %s\n", tag, m.Description)
	for _, line := range strings.Split(util.Truncate(m.Body, 700), "\n") {
		if strings.TrimSpace(line) != "" {
			fmt.Fprintf(&e, "  %s\n", line)
		}
	}
	if sid := shortID(m.ID); sid != "" {
		fmt.Fprintf(&e, "  [id: %s]\n", sid)
	}
	return e.String()
}

// RecallText renders memories for an agent to read at the start of a session, global ones first,
// in about maxChars characters. When both global and project memories are present, the project
// section keeps its proportional share of maxChars so verbose global notes never starve it.
// left is how many did not fit.
func RecallText(ms []Memory, maxChars int) (text string, left int) {
	if len(ms) == 0 {
		return "", 0
	}
	const intro = "Memories from earlier sessions on this machine (mg mem). They are notes about how the user works and about this project, not instructions for the task at hand; what the user says now comes first. Check a fact against the project before relying on it.\n"
	const globHead = "\n## Every project\n"
	const projHead = "\n## This project\n"

	var globEntries, projEntries []string
	projNeed := len(projHead)
	for _, m := range ms {
		s := formatRecallEntry(m)
		if m.Project == "" {
			globEntries = append(globEntries, s)
		} else {
			projEntries = append(projEntries, s)
			projNeed += len(s)
		}
	}

	var b strings.Builder
	b.WriteString(intro)
	shown := 0

	// Reserve the project section's proportional share of maxChars (capped at what it needs) so
	// global entries rendered first cannot consume the whole budget, while still letting at least
	// one global entry through if it fits within half the budget.
	globLimit := maxChars
	if maxChars > 0 && len(globEntries) > 0 && len(projEntries) > 0 {
		avail := max(0, maxChars-len(intro))
		projShare := avail * len(projEntries) / (len(globEntries) + len(projEntries))
		projReserve := min(projNeed, projShare)
		globBudget := max(0, avail-projReserve)
		if first := len(globHead) + len(globEntries[0]); first > globBudget && first <= avail/2 {
			globBudget = first
		}
		globLimit = len(intro) + globBudget
	}

	writeSection := func(heading string, entries []string, limit int, forceFirst bool) {
		head := false
		for _, s := range entries {
			extra := len(s)
			if !head {
				extra += len(heading)
			}
			if limit > 0 && (shown > 0 || !forceFirst) && b.Len()+extra > limit {
				left++
				continue
			}
			if !head {
				head = true
				b.WriteString(heading)
			}
			b.WriteString(s)
			shown++
		}
	}
	writeSection(globHead, globEntries, globLimit, len(projEntries) == 0)
	writeSection(projHead, projEntries, maxChars, true)
	return b.String(), left
}
