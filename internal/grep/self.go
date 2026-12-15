package grep

import (
	"strings"

	"github.com/veritas501/mem-grep/internal/ir"
)

// selfMaskedSpans returns byte ranges [start, end) in l.Text that belong to mg's own search
// invocations or search output, so searching for TERM does not match the mg command itself
// (neither the currently running call in the active session nor echoes of earlier mg searches).
// Non-search subcommands (mg mem, mg show, mg version, mg sessions without terms) are never masked.
func selfMaskedSpans(l ir.Line) [][2]int {
	switch l.Role {
	case ir.RoleTool:
		start, end, ok := toolCommandSpan(l.Text)
		if !ok {
			return nil
		}
		return mgSearchSpans(l.Text, start, end)
	case ir.RoleShell:
		const prefix = "USER SHELL $ "
		if !strings.HasPrefix(l.Text, prefix) {
			return nil
		}
		start := len(prefix)
		end := len(l.Text)
		if i := strings.Index(l.Text[start:], " (exit "); i >= 0 {
			end = start + i
		} else if i := strings.Index(l.Text[start:], " ⏎ "); i >= 0 {
			end = start + i
		}
		spans := mgSearchSpans(l.Text, start, end)
		if len(spans) > 0 && end < len(l.Text) && isPureMGSearch(l.Text[start:end]) {
			// The whole shell command was an mg search: mask its echoed output too.
			spans = append(spans, [2]int{end, len(l.Text)})
		}
		return spans
	case ir.RoleResult:
		if isMGSearchResult(l.Text) {
			return [][2]int{{0, len(l.Text)}}
		}
	}
	return nil
}

// isMGSearchResult reports whether a tool result line is mg's own search output.
func isMGSearchResult(text string) bool {
	return strings.Contains(text, " matched, newest first; ") ||
		strings.Contains(text, "-- no matches; searched ") ||
		strings.Contains(text, `{"type":"summary","matched":`)
}

// toolCommandSpan locates the shell command value inside a rendered tool call line such as
// "  → bash(command=…)" or "  → run_command(CommandLine=… (+WaitMsBeforeAsync,toolSummary))".
func toolCommandSpan(text string) (start, end int, ok bool) {
	open := strings.IndexByte(text, '(')
	if open < 0 || !strings.Contains(text[:open], "→ ") {
		return 0, 0, false
	}
	argsStart := open + 1
	args := text[argsStart:]
	var keyLen int
	for _, k := range []string{"command=", "cmd=", "CommandLine="} {
		if strings.HasPrefix(args, k) {
			keyLen = len(k)
			break
		}
	}
	if keyLen == 0 {
		return 0, 0, false
	}
	start = argsStart + keyLen
	end = len(text)
	if strings.HasSuffix(text, ")") {
		end--
	}
	if i := strings.LastIndex(text[start:end], " (+"); i >= 0 && strings.HasSuffix(text[start:end], ")") {
		end = start + i
	}
	if end <= start {
		return 0, 0, false
	}
	return start, end, true
}

// mgSearchSpans splits text[start:end] into shell command segments separated by unquoted
// control operators (;, &&, ||, |, newline) and returns the byte ranges of segments that invoke
// mg as a search command.
func mgSearchSpans(text string, start, end int) [][2]int {
	var spans [][2]int
	for _, seg := range splitShellSegments(text, start, end) {
		if isMGSearchSegment(text[seg[0]:seg[1]]) {
			spans = append(spans, seg)
		}
	}
	return spans
}

// isPureMGSearch reports whether every non-empty command segment (before any pipe) is an mg search.
func isPureMGSearch(cmd string) bool {
	segs := splitShellSegments(cmd, 0, len(cmd))
	if len(segs) == 0 {
		return false
	}
	// Only check the first command of the pipeline; pipes like `| head` just trim mg's output.
	return isMGSearchSegment(cmd[segs[0][0]:segs[0][1]])
}

// splitShellSegments splits text[start:end] on unquoted ;, &&, ||, |, \n and ⏎.
func splitShellSegments(text string, start, end int) [][2]int {
	var out [][2]int
	segStart := start
	var quote byte
	flush := func(segEnd int) {
		s, e := segStart, segEnd
		for s < e && isSpace(text[s]) {
			s++
		}
		for e > s && isSpace(text[e-1]) {
			e--
		}
		if e > s {
			out = append(out, [2]int{s, e})
		}
	}
	for i := start; i < end; i++ {
		c := text[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < end {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '\\':
			if i+1 < end {
				i++
			}
		case ';', '\n', '(', ')':
			flush(i)
			segStart = i + 1
		case '|':
			flush(i)
			if i+1 < end && text[i+1] == '|' {
				i++
			}
			segStart = i + 1
		case '&':
			if i+1 < end && text[i+1] == '&' {
				flush(i)
				i++
				segStart = i + 1
			}
		default:
			if strings.HasPrefix(text[i:end], "⏎") {
				flush(i)
				i += len("⏎") - 1
				segStart = i + 1
			}
		}
	}
	flush(end)
	return out
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }

// shellTokens splits a single shell segment into unquoted words.
func shellTokens(seg string) []string {
	var toks []string
	for i := 0; i < len(seg); {
		for i < len(seg) && isSpace(seg[i]) {
			i++
		}
		if i >= len(seg) {
			break
		}
		var b strings.Builder
		var quote byte
		for i < len(seg) {
			c := seg[i]
			if quote != 0 {
				if c == '\\' && quote == '"' && i+1 < len(seg) {
					i++
					b.WriteByte(seg[i])
				} else if c == quote {
					quote = 0
				} else {
					b.WriteByte(c)
				}
				i++
				continue
			}
			if isSpace(c) {
				break
			}
			if c == '\'' || c == '"' {
				quote = c
				i++
				continue
			}
			if c == '\\' && i+1 < len(seg) {
				i++
				b.WriteByte(seg[i])
				i++
				continue
			}
			b.WriteByte(c)
			i++
		}
		toks = append(toks, b.String())
	}
	return toks
}

func isEnvAssign(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		ok := c == '_' || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || (i > 0 && '0' <= c && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

func cmdBase(tok string) string {
	if i := strings.LastIndexByte(tok, '/'); i >= 0 {
		return tok[i+1:]
	}
	return tok
}

var mgValueFlags = map[string]bool{
	"-a": true, "--agent": true,
	"-p": true, "--project": true,
	"--since": true, "--until": true,
	"--path": true, "--color": true,
	"-n": true, "--limit": true,
	"--max-chars": true, "--width": true,
	"--timeout": true,
	"-r":        true, "--role": true,
	"-C": true, "--context": true,
	"-A": true, "--after": true,
	"-B": true, "--before": true,
}

func isRedirOnly(tok string) bool {
	switch tok {
	case ">", ">>", "<", "2>", "2>>", "&>", "1>":
		return true
	}
	return false
}

func hasRedir(tok string) bool {
	return strings.ContainsAny(tok, "<>")
}

// isMGSearchSegment reports whether a single shell command segment invokes mg (or mem-grep) to
// search sessions (including `mg search …` and `mg sessions TERM…`), rather than a non-search
// subcommand such as `mg mem`, `mg show`, `mg version` or `mg --daemon`.
func isMGSearchSegment(seg string) bool {
	toks := shellTokens(seg)
	i := 0
	for i < len(toks) {
		t := toks[i]
		if isEnvAssign(t) {
			i++
			continue
		}
		base := cmdBase(t)
		switch base {
		case "time", "env", "command", "builtin", "noglob":
			i++
			for i < len(toks) && (strings.HasPrefix(toks[i], "-") || isEnvAssign(toks[i])) {
				i++
			}
			continue
		case "timeout", "nice":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				i++
			}
			if base == "timeout" && i < len(toks) {
				i++ // skip duration argument
			}
			continue
		}
		break
	}
	if i >= len(toks) {
		return false
	}
	base := cmdBase(toks[i])
	if base != "mg" && base != "mem-grep" {
		return false
	}
	i++
	subcmd := ""
	terms := 0
	for i < len(toks) {
		t := toks[i]
		i++
		if t == "--" {
			terms += len(toks) - i
			break
		}
		if isRedirOnly(t) {
			if i < len(toks) {
				i++ // skip redirect target
			}
			continue
		}
		if hasRedir(t) {
			continue
		}
		if t == "--daemon" || t == "--version" || t == "-v" || t == "--help" || t == "-h" {
			return false
		}
		if strings.HasPrefix(t, "-") && t != "-" {
			if !strings.Contains(t, "=") && mgValueFlags[t] && i < len(toks) {
				i++
			}
			continue
		}
		if subcmd == "" && terms == 0 {
			switch t {
			case "mem", "show", "version", "help", "completion":
				return false
			case "search", "sessions":
				subcmd = t
				continue
			}
		}
		terms++
	}
	return terms > 0
}

// filterUnmasked drops match ranges that overlap any masked span.
func filterUnmasked(locs, masked [][2]int) [][2]int {
	if len(masked) == 0 || len(locs) == 0 {
		return locs
	}
	var out [][2]int
	for _, loc := range locs {
		blocked := false
		for _, m := range masked {
			if loc[0] < m[1] && m[0] < loc[1] {
				blocked = true
				break
			}
		}
		if !blocked {
			out = append(out, loc)
		}
	}
	return out
}
