package main

import "slices"

// answersHelp are the commands that print their own page or flags for a --help
// right after the word. Every other one is explained on the program's page.
var answersHelp = []string{
	"add-api-key", "add-key", "agent", "az", "azure", "claude", "completion", "config", "daemon", "drain", "drain-status", "fingerprint",
	"install-daemon", "install-launchd", "install-systemd", "kimi", "logout", "oai", "openai", "peer", "peers", "plot", "probe", "qwen", "recover",
	"relay", "remote", "remotes", "reset", "resume", "serve", "server", "servers", "sessions", "standby", "status", "supervise", "tenant",
	"tenants", "token", "whoami",
}

// onlyExplain turns a command line with --help or -h in it into one that only
// prints help, wherever the flag stands: `sr pick --help` used to pick, and
// `sr daemon stop --help` to stop the daemon. What comes after `--`, or belongs
// to an agent that the command starts, is not ours to read. args are folded
// (foldAccountGrammar).
func onlyExplain(args []string) []string {
	if len(args) < 2 || !remoteUnlocked() && isRemoteCommand(args[0]) {
		return args
	}
	word, ours := args[0], args[1:]
	switch {
	case word == "naked", word == "direct", word == "claude-aws", word == "claude-direct",
		word == "kimi" && !isKimiManagementCommand(ours), word == "qwen" && !isQwenManagementCommand(ours),
		word == "claude" && !isClaudeCommandWordAsTyped(ours[0]):
		ours = ours[:1]
	case word == "claude" && (ours[0] == "run" || ours[0] == "proxy"):
		ours = ours[:min(2, len(ours))]
	case word == "codex" && !isCodexAccountCommand(args):
		return args // Codex prints its own
	}
	if end := slices.Index(ours, "--"); end >= 0 {
		ours = ours[:end]
	}
	switch {
	case !slices.Contains(ours, "--help") && !slices.Contains(ours, "-h"):
		return args
	case word == "codex", word == "add" && ours[0] == "codex":
		return []string{word, ours[0], "--help"}
	case slices.Contains(answersHelp, word):
		return []string{word, "--help"}
	}
	if !isDirectSRCommand(word) && !slices.Contains([]string{"cx", "direct", "naked", "transcripts"}, word) {
		return args // no command of ours, and refused as one
	}
	return []string{"help"}
}
