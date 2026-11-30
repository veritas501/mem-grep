// Command mgd (mem-grep distill) turns past sessions into memories: in passes, by hand or as a
// daemon, it has a headless agent read the telling turns, checks what it proposes, keeps the
// memories where mg finds them and hands them to new sessions (docs/mem-distill.md).
package main

import (
	"os"

	"github.com/veritas501/mem-grep/internal/cli/mgd"
)

func main() { os.Exit(mgd.Execute(os.Args[1:])) }
