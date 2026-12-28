package parser

import (
	"bytes"
	"fmt"
	"path"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// ParseBash parses a Bash command string into a canonical Parsed struct.
//
// Malformed input is reported via Attributes.parse_error rather than a
// returned error, so callers can still consume the partial structural facts
// extracted from tokens that did parse.
func ParseBash(command string) Parsed {
	return parseBash(command, 0)
}

// maxNestedScripts bounds recursion into `sh -c` scripts.
const maxNestedScripts = 32

// UnresolvedScript is the attribute listing why a nested shell script could
// not be fully parsed. Its presence means the parsed facts are incomplete.
const UnresolvedScript = "unresolved_script"

// nestedShells run their -c operand as a script.
var nestedShells = map[string]struct{}{
	"sh": {}, "bash": {}, "zsh": {}, "dash": {}, "ksh": {}, "fish": {},
}

func parseBash(command string, depth int) Parsed {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return Parsed{}
	}

	parser := syntax.NewParser()
	file, err := parser.Parse(strings.NewReader(command), "")
	if err != nil {
		return Parsed{
			Attributes: map[string]any{"parse_error": err.Error()},
		}
	}

	p := Parsed{Attributes: map[string]any{}}
	syntax.Walk(file, func(node syntax.Node) bool {
		if node == nil {
			return false
		}
		switch n := node.(type) {
		case *syntax.Stmt:
			for _, r := range n.Redirs {
				if text := redirectText(r); text != "" {
					appendAttrString(&p, "redirections", text)
				}
			}
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
				p.Attributes["pipeline"] = true
			}
		case *syntax.Subshell:
			p.Attributes["subshell"] = true
		case *syntax.CallExpr:
			extractCall(n, &p, depth)
		}
		return true
	})
	return p
}

func extractCall(call *syntax.CallExpr, out *Parsed, depth int) {
	type token struct {
		text     string
		hasSubst bool
	}
	tokens := make([]token, 0, len(call.Args))
	for _, w := range call.Args {
		tokens = append(tokens, token{text: wordString(w), hasSubst: wordHasSubst(w)})
	}
	if len(tokens) == 0 {
		return
	}

	// Mark subshell when any word contains a command substitution.
	for _, t := range tokens {
		if t.hasSubst {
			out.Attributes["subshell"] = true
			break
		}
	}

	for len(tokens) > 0 && !tokens[0].hasSubst {
		name := path.Base(tokens[0].text)
		if _, ok := escalationPrefixes[name]; !ok && name != "env" {
			break
		}
		args := make([]string, len(tokens)-1)
		for i, token := range tokens[1:] {
			args[i] = token.text
		}
		count := commandPrefixArgs(name, args)
		if count < 0 {
			break
		}
		appendAttrString(out, "prefix_commands", name)
		tokens = tokens[count+1:]
	}
	if len(tokens) == 0 {
		return
	}
	if depth > 0 {
		if _, ok := literalWord(call.Args[len(call.Args)-len(tokens)]); !ok {
			appendAttrString(out, UnresolvedScript, "dynamic command: "+tokens[0].text)
		}
	}

	name := path.Base(tokens[0].text)
	rest := tokens[1:]
	out.Commands = append(out.Commands, name)

	// Identify the subcommand as the first non-flag, non-substitution token
	// that the subcommand tables actually recognize for this command. This
	// lets `git -C /foo branch -D feature` resolve `branch` even when global
	// flags precede it, while leaving non-subcommand commands like `rm /etc`
	// alone.
	subIdx := -1
	endOfFlags := false
	for i, t := range rest {
		if t.hasSubst {
			continue
		}
		if !endOfFlags && t.text == "--" {
			endOfFlags = true
			continue
		}
		if !endOfFlags && isFlag(t.text) {
			continue
		}
		if isKnownSubcommand(name, t.text) {
			subIdx = i
			break
		}
	}

	flags := []string{}
	positional := []string{}
	endOfFlags = false
	for i, t := range rest {
		// Words containing command substitutions (e.g. $(rm foo)) leak
		// implementation detail if appended verbatim — subshell attribute is
		// the authoritative signal.
		if t.hasSubst {
			continue
		}
		if !endOfFlags && t.text == "--" {
			endOfFlags = true
			continue
		}
		if !endOfFlags && isFlag(t.text) {
			flags = append(flags, debundleFlag(t.text)...)
			continue
		}
		// Deny-safe over-match: expose every registered-subcommand token so a
		// leaked flag value ("git -C commit") can't shadow the real subcommand.
		if isKnownSubcommand(name, t.text) {
			out.Subcommands = append(out.Subcommands, t.text)
		}
		// Drop the resolved subcommand from positional Targets so only real
		// refs remain.
		if i == subIdx {
			continue
		}
		positional = append(positional, t.text)
	}

	out.Flags = append(out.Flags, flags...)
	out.Targets = append(out.Targets, positional...)

	subcommand := ""
	if subIdx >= 0 {
		subcommand = rest[subIdx].text
	}
	verb := resolveVerb(name, subcommand, flags)
	if verb != "" {
		out.Actions = append(out.Actions, verb)
	}

	arguments := make([]any, len(rest))
	for i, word := range call.Args[len(call.Args)-len(rest):] {
		if value, ok := literalWord(word); ok {
			arguments[i] = value
		}
	}
	callSubIdx := subIdx
	if name == "git" {
		callSubIdx = gitSubcommandIndex(arguments)
	}
	var subcommandArgs []any
	callSubcommand := ""
	if callSubIdx >= 0 {
		callSubcommand, _ = arguments[callSubIdx].(string)
		subcommandArgs = arguments[callSubIdx+1:]
	}
	out.Calls = append(out.Calls, Call{
		Command:        name,
		Subcommand:     callSubcommand,
		Action:         verb,
		Targets:        positional,
		Flags:          flags,
		Arguments:      arguments,
		SubcommandArgs: subcommandArgs,
		ArgumentPairs:  argumentPairs(arguments),
	})

	if _, ok := nestedShells[name]; ok {
		script, ok := shellScript(call.Args[len(call.Args)-len(rest):])
		switch {
		case !ok:
		case depth >= maxNestedScripts:
			appendAttrString(out, UnresolvedScript, fmt.Sprintf("nested deeper than %d shells", maxNestedScripts))
		default:
			mergeParsed(out, parseBash(script, depth+1))
		}
	}
}

// shellScript returns the -c operand of a shell invocation's arguments.
func shellScript(args []*syntax.Word) (string, bool) {
	inline := false
	for i := 0; i < len(args); i++ {
		token := wordString(args[i])
		switch {
		case token == "--":
			if inline && i+1 < len(args) {
				return scriptText(args[i+1]), true
			}
			return "", false
		case token == "-o" || token == "+o" || token == "-O" || token == "+O":
			i++
		case strings.HasPrefix(token, "--"):
		case len(token) > 1 && (token[0] == '-' || token[0] == '+'):
			if token[0] == '-' && strings.ContainsRune(token[1:], 'c') {
				inline = true
			}
		default:
			if inline {
				return scriptText(args[i]), true
			}
			return "", false
		}
	}
	return "", false
}

// scriptText renders a script word as the shell would see it after quote
// removal; expansions stay unexpanded for the nested parse.
func scriptText(w *syntax.Word) string {
	var buf bytes.Buffer
	for _, part := range w.Parts {
		dq, ok := part.(*syntax.DblQuoted)
		if !ok {
			writeUnquoted(&buf, part, part)
			continue
		}
		for _, inner := range dq.Parts {
			writeUnquoted(&buf, &syntax.DblQuoted{Parts: []syntax.WordPart{inner}}, inner)
		}
	}
	return buf.String()
}

// writeUnquoted writes the value of a quoted part, or its source when the part
// expands.
func writeUnquoted(buf *bytes.Buffer, quoted, source syntax.WordPart) {
	if value, ok := literalWord(&syntax.Word{Parts: []syntax.WordPart{quoted}}); ok {
		buf.WriteString(value)
		return
	}
	_ = syntax.NewPrinter().Print(buf, source)
}

func mergeParsed(out *Parsed, nested Parsed) {
	out.Actions = append(out.Actions, nested.Actions...)
	out.Commands = append(out.Commands, nested.Commands...)
	out.Subcommands = append(out.Subcommands, nested.Subcommands...)
	out.Targets = append(out.Targets, nested.Targets...)
	out.Flags = append(out.Flags, nested.Flags...)
	out.Calls = append(out.Calls, nested.Calls...)
	for key, value := range nested.Attributes {
		if key == "parse_error" {
			appendAttrString(out, UnresolvedScript, fmt.Sprintf("nested script does not parse: %v", value))
			continue
		}
		if values, ok := value.([]string); ok {
			for _, v := range values {
				appendAttrString(out, key, v)
			}
			continue
		}
		out.Attributes[key] = value
	}
}

// isKnownSubcommand reports whether `<name> <candidate>` is registered in any
// subcommand verb table. Used to disambiguate global-flag arguments (e.g.
// `git -C /foo`) from real subcommands (e.g. `git branch`).
func isKnownSubcommand(name, candidate string) bool {
	key := name + " " + candidate
	if _, ok := bashSubcommandVerbs[key]; ok {
		return true
	}
	if _, ok := destructiveFlagVerbs[key]; ok {
		return true
	}
	if _, ok := bashKnownSubcommands[key]; ok {
		return true
	}
	return false
}

func isFlag(token string) bool {
	return strings.HasPrefix(token, "-") && token != "-"
}

// debundleFlag splits short bundles (-rf -> -r -f) and long opts with values
// (--opt=v -> --opt). It is arity-blind, so attached short values (-mfoo) and
// single-dash long options (-name) over-split per char (documented R6 limit).
func debundleFlag(token string) []string {
	if strings.HasPrefix(token, "--") {
		if eq := strings.IndexByte(token, '='); eq > 2 {
			return []string{token[:eq]}
		}
		return []string{token}
	}
	chars := token[1:]
	if len(chars) < 2 {
		return []string{token}
	}
	out := make([]string, 0, len(chars))
	for _, c := range chars {
		out = append(out, "-"+string(c))
	}
	return out
}

func resolveVerb(name, subcommand string, flags []string) string {
	if subcommand != "" {
		key := name + " " + subcommand
		if override, ok := destructiveFlagVerbs[key]; ok {
			for _, f := range flags {
				if v, hit := override[f]; hit {
					return v
				}
			}
		}
		if v, ok := bashSubcommandVerbs[key]; ok {
			return v
		}
	}
	return bashVerbs[name]
}

func commandPrefixArgs(command string, args []string) int {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return i + 1
		}
		if command == "env" {
			if strings.Contains(arg, "=") && !strings.HasPrefix(arg, "-") {
				continue
			}
			switch arg {
			case "-i", "--ignore-environment", "-":
				continue
			case "-u", "--unset", "-C", "--chdir":
				if i+1 >= len(args) {
					return -1
				}
				i++
				continue
			}
			if strings.HasPrefix(arg, "--unset=") || strings.HasPrefix(arg, "--chdir=") {
				continue
			}
		} else {
			switch arg {
			case "-n", "-E", "-H", "-k", "-K", "--non-interactive", "--preserve-env":
				continue
			case "-u", "-g", "-h", "-p", "-C", "-D", "-R", "-T", "--user", "--group", "--host", "--prompt", "--chdir", "--chroot":
				if i+1 >= len(args) {
					return -1
				}
				i++
				continue
			}
			if strings.HasPrefix(arg, "--") && strings.Contains(arg, "=") {
				continue
			}
		}
		if strings.HasPrefix(arg, "-") {
			return -1
		}
		return i
	}
	return len(args)
}

func literalWord(w *syntax.Word) (string, bool) {
	// A lone bracket is the test command; a pattern needs the closing one.
	if w.Lit() == "[" {
		return "[", true
	}
	literal := true
	syntax.Walk(w, func(node syntax.Node) bool {
		switch n := node.(type) {
		case nil, *syntax.Word, *syntax.SglQuoted:
		case *syntax.DblQuoted:
			if n.Dollar {
				literal = false
			}
		case *syntax.Lit:
		default:
			literal = false
		}
		return literal
	})
	if !literal {
		return "", false
	}
	// Unquoted tilde and glob patterns depend on the filesystem or environment.
	// Bash expands a tilde only at the start of a word or after = or :, so
	// revision syntax like HEAD~1 stays literal.
	for i, part := range w.Parts {
		lit, ok := part.(*syntax.Lit)
		if !ok {
			continue
		}
		if strings.ContainsAny(lit.Value, "*?[") ||
			(i == 0 && strings.HasPrefix(lit.Value, "~")) ||
			strings.Contains(lit.Value, "=~") || strings.Contains(lit.Value, ":~") {
			return "", false
		}
	}
	values, err := expand.Fields(nil, w)
	if err != nil || len(values) != 1 {
		return "", false
	}
	return values[0], true
}

func argumentPairs(arguments []any) []ArgumentPair {
	pairs := []ArgumentPair{}
	for i, arg := range arguments {
		value, ok := arg.(string)
		if !ok {
			continue
		}
		if i+1 < len(arguments) {
			if next, ok := arguments[i+1].(string); ok {
				pairs = append(pairs, ArgumentPair{First: value, Second: next})
			}
		}
		if strings.HasPrefix(value, "--") {
			if first, second, ok := strings.Cut(value, "="); ok {
				pairs = append(pairs, ArgumentPair{First: first, Second: second})
			}
		}
	}
	return pairs
}

func gitSubcommandIndex(arguments []any) int {
	for i := 0; i < len(arguments); i++ {
		arg, ok := arguments[i].(string)
		if !ok {
			return -1
		}
		switch arg {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--config-env", "--super-prefix":
			i++
		case "--":
			if i+1 < len(arguments) {
				return i + 1
			}
			return -1
		default:
			if !strings.HasPrefix(arg, "-") {
				return i
			}
		}
	}
	return -1
}

func wordString(w *syntax.Word) string {
	if w == nil {
		return ""
	}
	if value, ok := literalWord(w); ok {
		return value
	}
	if lit := w.Lit(); lit != "" {
		return lit
	}
	var buf bytes.Buffer
	if err := syntax.NewPrinter().Print(&buf, w); err != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}

func wordHasSubst(w *syntax.Word) bool {
	if w == nil {
		return false
	}
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.CmdSubst:
			return true
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				if _, ok := inner.(*syntax.CmdSubst); ok {
					return true
				}
			}
		}
	}
	return false
}

func redirectText(r *syntax.Redirect) string {
	if r == nil {
		return ""
	}
	var n string
	if r.N != nil {
		n = r.N.Value
	}
	word := wordString(r.Word)
	return fmt.Sprintf("%s%s%s", n, r.Op.String(), word)
}

func appendAttrString(out *Parsed, key, value string) {
	existing, _ := out.Attributes[key].([]string)
	if slices.Contains(existing, value) {
		return
	}
	out.Attributes[key] = append(existing, value)
}
