package main

import (
	"fmt"
	"strings"
)

// Use the machine-readable help as the single vocabulary for all shells.
func handleCompletion(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: gssh completion bash|zsh|fish")
	}
	shell := strings.ToLower(args[0])
	var names []string
	var body strings.Builder
	for _, cmd := range help().Commands {
		if cmd.Name == "ssh-style" {
			continue
		}
		aliases := append([]string{cmd.Name}, cmd.Aliases...)
		names = append(names, aliases...)
		var flags []string
		for _, f := range cmd.Flags {
			for _, name := range strings.Split(f.Name, ", ") {
				flags = append(flags, name)
				if shell == "fish" {
					opt := "-s"
					if strings.HasPrefix(name, "--") {
						opt = "-l"
					}
					value := ""
					if f.Type != "bool" {
						value = " -r"
					}
					fmt.Fprintf(&body, "complete -c gssh -n '__fish_seen_subcommand_from %s' %s %s%s\n", strings.Join(aliases, " "), opt, strings.TrimLeft(name, "-"), value)
				}
			}
		}
		if cmd.Name == "completion" {
			flags = []string{"bash", "zsh", "fish"}
		}
		if len(flags) == 0 {
			continue
		}
		pattern := strings.Join(aliases, "|")
		words := strings.Join(flags, " ")
		switch shell {
		case "bash":
			fmt.Fprintf(&body, "    %s) opts='%s' ;;\n", pattern, words)
		case "zsh":
			fmt.Fprintf(&body, "    %s) opts=(%s) ;;\n", pattern, words)
		}
	}
	commands := strings.Join(names, " ")
	switch shell {
	case "bash":
		fmt.Printf(`_gssh_completions() {
  local opts='%s'
  if (( COMP_CWORD > 1 )); then
    opts=''
    case "${COMP_WORDS[1]}" in
%s    esac
  fi
  COMPREPLY=( $(compgen -W "$opts" -- "${COMP_WORDS[COMP_CWORD]}") )
}
complete -o default -F _gssh_completions gssh
`, commands, body.String())
	case "zsh":
		fmt.Printf(`#compdef gssh
_gssh() {
  local -a opts
  if (( CURRENT == 2 )); then
    opts=(%s)
  else
    case "$words[2]" in
%s    esac
  fi
  compadd -- "$opts[@]" || _files
}
compdef _gssh gssh
`, commands, body.String())
	case "fish":
		fmt.Printf("complete -c gssh -f -n '__fish_use_subcommand' -a '%s'\n", commands)
		fmt.Println("complete -c gssh -n '__fish_seen_subcommand_from completion' -a 'bash zsh fish'")
		fmt.Println("complete -c gssh -l profile -r -d 'Isolate agent sessions and history'")
		fmt.Println("complete -c gssh -l socket -s S -r -d 'Unix socket'")
		fmt.Println("complete -c gssh -n '__fish_seen_subcommand_from workspace' -a 'list create remove exec'")
		fmt.Println("complete -c gssh -n '__fish_seen_subcommand_from skill' -a 'install show'")
		fmt.Print(body.String())
	default:
		return fmt.Errorf("unsupported shell %q", shell)
	}
	return nil
}
