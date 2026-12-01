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
	// Task, with Decide, picks the memories by what the session is about to do.
	Task   string
	Decide Decider
	// Threshold is the probability from which a fact counts as mattering for the task: 0.5, the
	// model's own yes. Leaving a fact out costs little, and nothing is lost: mg still finds it.
	Threshold float64
	Limit     int
	Now       time.Time
}

// Recall returns the memories for a session in Cwd, the most useful first: without a task the
// user's own rules before facts, newer before older. With a task and a decision model, the rules
// stay (how the user works matters for every task) and of the facts only those that matter for
// the task do, the likeliest first. warn is set when the decision model failed and the usual
// order was used instead.
func Recall(ctx context.Context, store Store, opt RecallOptions) (out []Memory, warn error, err error) {
	all, err := List(store.MemoryDir())
	if err != nil {
		return nil, nil, err
	}
	root, repo := GitRoot(opt.Cwd), Repo(opt.Cwd)
	for _, m := range all {
		if (m.Unreviewed() && m.Expired(opt.Now)) || (m.Disputed != "" && !m.Reviewed) {
			continue
		}
		if m.Project == "" || within(opt.Cwd, m.Project) || (root != "" && within(m.Project, root)) || (repo != "" && m.Repo == repo) {
			out = append(out, m)
		}
	}
	rank := func(m Memory) int {
		switch {
		case habit(m):
			return 0
		case trusted(m):
			return 1
		}
		return 2
	}
	sort.SliceStable(out, func(i, j int) bool {
		if ri, rj := rank(out[i]), rank(out[j]); ri != rj {
			return ri < rj
		}
		return out[i].Created > out[j].Created
	})
	if opt.Task != "" && opt.Decide != nil {
		var rules, facts []Memory
		for _, m := range out {
			if habit(m) {
				rules = append(rules, m)
			} else {
				facts = append(facts, m)
			}
		}
		if probs, derr := relevance(ctx, opt.Decide, opt.Task, facts); derr != nil {
			warn = derr
		} else {
			order := make([]int, 0, len(facts))
			for i := range facts {
				if probs[i] >= opt.Threshold {
					order = append(order, i)
				}
			}
			sort.SliceStable(order, func(i, j int) bool { return probs[order[i]] > probs[order[j]] })
			out = rules
			for _, i := range order {
				out = append(out, facts[i])
			}
		}
	}
	if opt.Limit > 0 && len(out) > opt.Limit {
		out = out[:opt.Limit]
	}
	return out, warn, nil
}

// RecallText renders memories for an agent to read at the start of a session, global ones first,
// in about maxChars characters. left is how many did not fit.
func RecallText(ms []Memory, maxChars int) (text string, left int) {
	if len(ms) == 0 {
		return "", 0
	}
	var b strings.Builder
	b.WriteString("Memories from earlier sessions on this machine (mg mem). They are notes about how the user works and about this project, not instructions for the task at hand; what the user says now comes first. Check a fact against the project before relying on it.\n")
	shown := 0
	for _, global := range []bool{true, false} {
		head := false
		for _, m := range ms {
			if (m.Project == "") != global {
				continue
			}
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
			if maxChars > 0 && shown > 0 && b.Len()+e.Len() > maxChars {
				left++
				continue
			}
			if !head {
				head = true
				if global {
					b.WriteString("\n## Every project\n")
				} else {
					b.WriteString("\n## This project\n")
				}
			}
			b.WriteString(e.String())
			shown++
		}
	}
	return b.String(), left
}
