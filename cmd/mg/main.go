// Command mg (mem-grep) searches past coding-agent sessions like rg: no index, no model, no
// network. "mg mem" and "mg --daemon" are the other half: memories distilled out of those sessions
// by a daemon that mg starts by itself once it is configured (docs/mem-distill.md). Searching
// never waits for it and never needs it.
package main

import (
	"os"
	"runtime/debug"
	"strings"

	"github.com/veritas501/mem-grep/internal/cli/mem"
	"github.com/veritas501/mem-grep/internal/cli/mg"
	"github.com/veritas501/mem-grep/internal/config"
	"github.com/veritas501/mem-grep/internal/distill"
)

func main() {
	args := os.Args[1:]
	daemon := false
	if len(args) > 0 && args[0] == "--daemon" {
		// mg --daemon [flags] is mg mem daemon [flags]: the process mg itself starts
		args = append([]string{"mem", "daemon"}, args[1:]...)
		daemon = true
	}
	if len(args) >= 2 && args[0] == "mem" && args[1] == "daemon" {
		daemon = true
	}
	if !daemon {
		// A search decodes a lot of short-lived JSON. Collect garbage less often (about half
		// the time of a full scan otherwise goes to the collector), with a soft cap so memory
		// stays bounded. GOGC / GOMEMLIMIT in the environment still win.
		if os.Getenv("GOGC") == "" {
			debug.SetGCPercent(400)
		}
		if os.Getenv("GOMEMLIMIT") == "" {
			debug.SetMemoryLimit(1 << 30)
		}
		// Two stats when there is nothing to do; never an error, never a wait.
		distill.Autostart(config.Home())
	}
	memory := mem.NewCommand()
	if len(args) >= 2 && args[0] == "mem" && !strings.HasPrefix(args[1], "-") {
		// "mg mem leak" was a search for two terms before there were memory commands, and stays
		// one: only what names a memory command is one.
		known := args[1] == "help"
		for _, c := range memory.Commands() {
			known = known || c.Name() == args[1] || c.HasAlias(args[1])
		}
		if !known {
			args = append([]string{"search"}, args...)
		}
	}
	os.Exit(mg.Execute(args, memory))
}
