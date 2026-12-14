package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Completer is optionally implemented by command handlers to provide
// custom completions for positional arguments. args holds the positional
// arguments typed before the word being completed, so len(args) is the
// position being completed.
type Completer interface {
	Complete(ctx context.Context, args []string) []Completion
}

// FlagCompleter is optionally implemented by command handlers to provide
// completions for the value of a non-boolean flag. flag is the flag's long
// name without dashes, and args holds the positional arguments typed so far.
type FlagCompleter interface {
	CompleteFlag(ctx context.Context, flag string, args []string) []Completion
}

// Completion represents a single shell completion suggestion.
type Completion struct {
	Value       string
	Description string
}

// handleCompletion checks if args[0] is "completion" or "__complete" and
// handles them directly. Returns true if handled, false otherwise.
func (a *App) handleCompletion(args []string) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case "completion":
		return a.handleCompletionScript(args[1:]), true
	case "__complete":
		a.handleCompleteRequest(args[1:])
		return 0, true
	}
	return 0, false
}

func (a *App) handleCompletionScript(args []string) int {
	if len(args) != 1 {
		fmt.Fprintf(
			a.output,
			"Usage: %s completion <bash|zsh|fish>\n",
			a.name,
		)
		return 1
	}
	// Use the actual binary name so the completion script matches
	// whatever name the binary was installed as.
	binName := filepath.Base(os.Args[0])

	// Completion scripts and __complete output go to stdout, not
	// a.output (which defaults to stderr). The shell reads stdout.
	switch args[0] {
	case "bash":
		writeBashCompletion(a.stdout, binName)
	case "zsh":
		writeZshCompletion(a.stdout, binName)
	case "fish":
		writeFishCompletion(a.stdout, binName)
	default:
		fmt.Fprintf(
			a.output,
			"unsupported shell %q, expected bash, zsh, or fish\n",
			args[0],
		)
		return 1
	}
	return 0
}

func (a *App) handleCompleteRequest(args []string) {
	completions := a.computeCompletions(context.Background(), args)
	for _, c := range completions {
		if c.Description != "" {
			fmt.Fprintf(a.stdout, "%s\t%s\n", c.Value, c.Description)
		} else {
			fmt.Fprintf(a.stdout, "%s\n", c.Value)
		}
	}
}

var shellCompletions = []Completion{
	{Value: "bash", Description: "Bash completion script"},
	{Value: "zsh", Description: "Zsh completion script"},
	{Value: "fish", Description: "Fish completion script"},
}

func (a *App) computeCompletions(
	ctx context.Context, args []string,
) []Completion {
	// The last arg is the word being completed. The ones before it are done
	// and decide which command, flag, or position is being completed.
	var current string
	if len(args) > 0 {
		current = args[len(args)-1]
		args = args[:len(args)-1]
	}

	if len(args) == 1 && args[0] == "completion" {
		return filterCompletions(shellCompletions, current)
	}

	// Walk the command tree to find the deepest matching node.
	children := a.children
	var currentNode Node
	consumed := 0
	for consumed < len(args) {
		found := false
		for _, child := range children {
			if nodeMatches(child, args[consumed]) {
				currentNode = child
				switch n := child.(type) {
				case *commandNode:
					children = n.children
				case *groupNode:
					children = n.children
				}
				found = true
				break
			}
		}
		if !found {
			break
		}
		consumed++
	}

	fs := a.completionFlagSet(currentNode)
	if strings.HasPrefix(current, "-") {
		return completeFlags(fs, current)
	}

	var handler Runnable
	if cn, ok := currentNode.(*commandNode); ok {
		handler = cn.handler
	}

	positional, pending := splitCompletedArgs(fs, args[consumed:])
	if pending != nil {
		// A flag is waiting for its value, so subcommands and positional
		// args would be wrong here even when nothing better is known.
		if fc, ok := handler.(FlagCompleter); ok {
			return filterCompletions(fc.CompleteFlag(ctx, pending.long, positional), current)
		}
		return nil
	}

	var completions []Completion
	if len(positional) == 0 {
		for _, child := range children {
			completions = append(completions, Completion{
				Value:       child.nodeName(),
				Description: child.nodeDesc(),
			})
		}
	}
	if comp, ok := handler.(Completer); ok {
		completions = append(completions, comp.Complete(ctx, positional)...)
	}
	return filterCompletions(completions, current)
}

// completionFlagSet returns the flags accepted at node: the command's own
// flags plus the global flags. Completion has no way to report errors, so a
// broken flag definition yields an empty set.
func (a *App) completionFlagSet(node Node) *FlagSet {
	fs := newFlagSet()
	if cn, ok := node.(*commandNode); ok {
		built, _, err := buildFlagSet(cn.handler)
		if err != nil {
			return newFlagSet()
		}
		fs = built
	}
	if a.globals != nil {
		if _, err := addGlobalsToFlagSet(fs, a.globals); err != nil {
			return newFlagSet()
		}
	}
	return fs
}

// splitCompletedArgs separates positional args from flags and their values.
// If the last arg is a flag still waiting for its value, that flag is
// returned as pending.
func splitCompletedArgs(fs *FlagSet, args []string) (positional []string, pending *flagDef) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return append(positional, args[i+1:]...), nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		def := valueFlag(fs, arg)
		if def == nil {
			continue
		}
		if i == len(args)-1 {
			return positional, def
		}
		i++
	}
	return positional, nil
}

// valueFlag returns the flag named by arg when it takes its value from the
// next arg, or nil for bool flags, inline values, and unknown flags.
func valueFlag(fs *FlagSet, arg string) *flagDef {
	if strings.Contains(arg, "=") {
		return nil
	}
	var def *flagDef
	if name, ok := strings.CutPrefix(arg, "--"); ok {
		def = fs.byLong[name]
	} else {
		def = fs.byShort[arg[1:]]
	}
	if def == nil || def.isBool {
		return nil
	}
	return def
}

func filterCompletions(completions []Completion, prefix string) []Completion {
	var out []Completion
	for _, c := range completions {
		if strings.HasPrefix(c.Value, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func completeFlags(fs *FlagSet, current string) []Completion {
	defs := append(fs.defs, &flagDef{long: "help", usage: "show help"})

	prefix := strings.TrimLeft(current, "-")
	var completions []Completion
	seen := map[string]bool{}
	for _, d := range defs {
		flag := "--" + d.long
		if seen[flag] {
			continue
		}
		seen[flag] = true
		if strings.HasPrefix(d.long, prefix) {
			completions = append(completions, Completion{
				Value:       flag,
				Description: d.usage,
			})
		}
	}
	return completions
}

// writeBashCompletion outputs a bash completion script for the given app.
func writeBashCompletion(w io.Writer, appName string) {
	fmt.Fprintf(w, `_%[1]s_completions() {
    local args=("${COMP_WORDS[@]:1:$COMP_CWORD}")
    local val desc
    COMPREPLY=()
    while IFS=$'\t' read -r val desc; do
        [[ -n "$val" ]] && COMPREPLY+=("$val")
    done < <(%[1]s __complete "${args[@]}" 2>/dev/null)
}
complete -F _%[1]s_completions %[1]s
`, appName)
}

// writeZshCompletion outputs a zsh completion script for the given app.
func writeZshCompletion(w io.Writer, appName string) {
	fmt.Fprintf(w, `#compdef %[1]s

_%[1]s() {
    local -a completions
    local IFS=$'\n'
    local args=("${words[@]:1:$CURRENT-1}")
    completions=($(${words[1]} __complete "${args[@]}" 2>/dev/null))
    local -a descs
    for line in "${completions[@]}"; do
        if [[ "$line" == *$'\t'* ]]; then
            local val="${line%%%%$'\t'*}"
            local desc="${line#*$'\t'}"
            descs+=("${val//:/\\:}:${desc}")
        else
            descs+=("${line//:/\\:}")
        fi
    done
    _describe 'completions' descs
}

compdef _%[1]s %[1]s
`, appName)
}

// writeFishCompletion outputs a fish completion script for the given app.
func writeFishCompletion(w io.Writer, appName string) {
	fmt.Fprintf(w, `function __%[1]s_complete
    set -l words (commandline -opc)
    set -l current (commandline -ct)
    %[1]s __complete $words[2..-1] "$current" 2>/dev/null
end
complete -c %[1]s -f -a '(__%[1]s_complete)'
`, appName)
}
