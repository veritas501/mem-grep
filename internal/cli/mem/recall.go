package mem

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/veritas501/mem-grep/internal/distill"
)

func recallCmd(a *app) *cobra.Command {
	var cwd, task string
	var limit, maxChars int
	var hook bool
	cmd := &cobra.Command{
		Use:   "recall",
		Short: "The memories a session in this directory should start with",
		Long: `Print the memories of every project and of the project the current directory is in — never
those of another project. Run it at the start of a session.

Without --task the user's own rules come first, then facts, newer before older. With --task TEXT
and a [decide] endpoint in the settings, the facts that do not matter for the task are left out.
Memories on probation are marked unreviewed; expired ones are left out.

--hook is for Claude Code's SessionStart hook: it reads the hook's JSON on standard input (for the
working directory) and prints the memories as additional context. In ~/.claude/settings.json:

  {"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "mg mem recall --hook"}]}]}}`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if hook {
				// A hook must never get in the way of a session: whatever goes wrong, say nothing.
				var in struct {
					Cwd string `json:"cwd"`
				}
				if data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20)); err == nil {
					_ = json.Unmarshal(data, &in)
				}
				if in.Cwd != "" {
					cwd = in.Cwd
				}
			}
			if cwd == "" {
				var err error
				if cwd, err = os.Getwd(); err != nil {
					return err
				}
			}
			set, err := distill.LoadSettings(a.store.Home)
			if err != nil && !hook {
				return err
			}
			ms, warn, err := distill.Recall(cmd.Context(), a.store, distill.RecallOptions{Cwd: cwd, Task: task, Decide: distill.HTTPDecider(set.Decide), Fast: distill.FastDecider(set.Decide), Threshold: 0.5, Limit: limit, Now: a.now()})
			if hook {
				text, _ := distill.RecallText(ms, maxChars)
				if err != nil || text == "" {
					return nil
				}
				return json.NewEncoder(a.out).Encode(map[string]any{"hookSpecificOutput": map[string]string{"hookEventName": "SessionStart", "additionalContext": text}})
			}
			if err != nil {
				return err
			}
			if warn != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "mg: the decision model failed, showing the usual order: %v\n", warn)
			}
			text, left := distill.RecallText(ms, maxChars)
			if text == "" {
				a.printf("-- no memories for this directory or for every project\n")
				return exitCode(1)
			}
			a.printf("%s\n-- %s", text, plural(len(ms)-left, "memory"))
			if left > 0 {
				a.printf("; %d more did not fit (--max-chars)", left)
			}
			a.printf("; search all of them with: mg -r memory TERM; remove stale: mg mem rm ID\n")
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&cwd, "cwd", "", "the session's directory (default: the current one)")
	f.StringVar(&task, "task", "", "what the session is about to do: leaves out the facts that do not matter for it (needs [decide] in the settings)")
	f.IntVarP(&limit, "limit", "n", 12, "at most N memories (0 = all)")
	f.IntVar(&maxChars, "max-chars", 6000, "print about N characters at most (0 = no limit)")
	f.BoolVar(&hook, "hook", false, "act as Claude Code's SessionStart hook: JSON in, JSON out")
	return cmd
}
