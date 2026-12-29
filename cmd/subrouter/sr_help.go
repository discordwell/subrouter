package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
)

// help is `sr help`: the commands of every day, all of them, or one.
func (r srRunner) help(ctx context.Context, args []string) error {
	program := r.programOrSubrouter()
	switch {
	case len(args) == 0:
		fmt.Fprint(r.out, "Your Claude and Codex accounts as one pool, and the agents that work on it.\n\n")
		var everyDay []*command
		for _, c := range rows() {
			if c.is(daily) {
				everyDay = append(everyDay, c)
			}
		}
		r.printCommands(everyDay)
		fmt.Fprintf(r.out, "\n%[1]s help all shows every command, and %[1]s <command> --help one with its options.\n", program)
		return nil
	case args[0] == "all":
		for _, section := range table {
			var shown []*command
			for i := range section.rows {
				if section.rows[i].shown() {
					shown = append(shown, &section.rows[i])
				}
			}
			if len(shown) > 0 {
				fmt.Fprintf(r.out, "%s:\n", section.title)
				r.printCommands(shown)
				fmt.Fprintln(r.out)
			}
		}
		fmt.Fprintf(r.out, "%s <command> --help shows one with its options.\n", program)
		return nil
	}
	c, more, err := readLine(program, args)
	if err != nil {
		return err
	}
	if takes := strings.Split(strings.Trim(c.args, "[]"), "|"); len(more) > 0 && !asksForHelp(c, more) && !slices.Contains(takes, more[0]) && (c.words != "codex" || !isKnownCodexCommand(more[0])) {
		return unknownCommand(program, c, more[0]) // sr help claude kill
	}
	return r.printPage(ctx, c)
}

// commandColumn is as wide as most commands with their arguments. What a longer one does stands on the next line.
const commandColumn = 34

func (r srRunner) printCommands(shown []*command) {
	for _, c := range shown {
		typed := strings.TrimSpace(r.programOrSubrouter() + " " + c.words + " " + c.args)
		switch {
		case c.words == "": // subrouter alone shows this page
			typed = "sr"
		case strings.HasPrefix(c.words, "subrouter "):
			typed = c.words
		}
		if len(typed) > commandColumn {
			fmt.Fprintf(r.out, "  %s\n", typed)
			typed = ""
		}
		fmt.Fprintf(r.out, "  %-*s  %s\n", commandColumn, typed, c.about)
	}
}

// printPage explains one command: how it is typed, what it does, its own options, and the commands below it.
func (r srRunner) printPage(ctx context.Context, c *command) error {
	fmt.Fprintf(r.out, "%s\n\n%s.\n", usageOf(r.programOrSubrouter(), c.words), c.about)
	if more := strings.TrimSpace(c.explained()); more != "" {
		fmt.Fprintf(r.out, "\n%s\n", more)
	}
	if below := c.below(); len(below) > 0 {
		fmt.Fprintln(r.out)
		r.printCommands(below)
	}
	if c.is(ownFlags) {
		fmt.Fprintln(r.out)
		if err := c.run(r, ctx, []string{"--help"}); !errors.Is(err, flag.ErrHelp) {
			return err
		}
	}
	return nil
}
