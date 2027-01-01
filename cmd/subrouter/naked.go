package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/storepath"
)

// naked runs a coding agent without subrouter, preserving every argument and
// everything that the person set.
func naked(args []string) error { return nakedIn(os.Environ(), args) }

// nakedIn is the same with other variables than this process has.
func nakedIn(variables, args []string) error {
	agent := "codex"
	if len(args) > 0 {
		switch args[0] {
		case "claude", "codex", "opencode", "pi", "qwen", "kimi", "gemini", "agy":
			agent, args = args[0], args[1:]
		}
	}
	path, err := exec.LookPath(agent)
	if err != nil {
		return fmt.Errorf("%s is not installed or is not on PATH; install it before running `sr naked %s`", agent, agent)
	}
	env := map[string]string{}
	for _, item := range variables {
		if name, value, ok := strings.Cut(item, "="); ok && !strings.HasPrefix(name, "SUBROUTER_") && !strings.HasPrefix(name, "CODEROUTER_") {
			env[name] = value
		}
	}
	if agent == "claude" {
		cleanup := func() {}
		if args, cleanup, err = nakedClaude(args, env); err != nil {
			return err
		}
		defer cleanup()
	}
	if agent == "codex" {
		args = append(codexOwnRoutes(), args...)
	}
	cmd := exec.Command(path, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	for name, value := range env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	return cmd.Run()
}

// codexOwnRoutes has Codex ask its own providers where its settings lead it to the pool: at this daemon's address, or as setup writes
// all four of them for any. An option can take none of them back, so each says what Codex 0.180 goes by without it. Behind the empty one
// Codex finds the address of its turns by the login. The person's own words come after these, and count.
func codexOwnRoutes() (words []string) {
	path, err := defaultCodexConfigPath()
	if err != nil {
		return nil
	}
	body, _ := os.ReadFile(path) // Codex says itself what is wrong with the file
	values := topLevelTomlStrings(string(body))
	setups := codexRoutes(codexProxyRootURL(values["openai_base_url"]))
	maps.DeleteFunc(values, func(key, _ string) bool { return setups[key] == "" })
	const api = "https://api.openai.com/v1"
	own := map[string]string{"chatgpt_base_url": "https://chatgpt.com/backend-api/", "experimental_realtime_ws_base_url": api,
		"experimental_realtime_webrtc_call_base_url": "https://chatgpt.com/backend-api/codex"}
	if login, _, _ := accounts.ReadActiveCodexAuth(); (accounts.StoredCodexAccount{Auth: login}).IsAPIKey() {
		own["experimental_realtime_webrtc_call_base_url"] = api
	}
	for _, key := range codexRoutingConfigKeys {
		if maps.Equal(values, setups) || claudeBaseURLAddresses(values[key], codexProxyRootURL(localBaseURL())) {
			words = append(words, "-c", key+"="+strconv.Quote(own[key]))
		}
	}
	return words
}

// nakedClaude takes the way to the pool out of env, and out of what Claude Code
// will read in the person's settings.json, which goes before its environment:
// there only a --settings goes before it.
func nakedClaude(args []string, env map[string]string) ([]string, func(), error) {
	// The claude-route shim lists what it set, and adds nothing when it is off.
	for _, name := range strings.Fields(env["CLAUDE_ROUTE_SET"]) {
		delete(env, name)
	}
	delete(env, "CLAUDE_ROUTE_SET")
	env["CLAUDE_ROUTE"] = "off"
	for name, own := range claudePoolRoute(env) {
		if env[name] = own; own == "" {
			delete(env, name)
		}
	}

	settings, err := managedClaudeEnv(cmp.Or(env["CLAUDE_CONFIG_DIR"], claude.DefaultStoreForReadOnlyInspection().SharedStateDir))
	route := claudePoolRoute(settings)
	if err != nil || len(route) == 0 {
		return args, func() {}, nil // Claude Code says itself what is wrong with the file
	}
	over := map[string]any{}
	for name, own := range route {
		over[name] = cmp.Or(own, env[name])
	}
	body := map[string]any{"env": over}
	typed, err := claudeCLISettingsValues(args)
	if err != nil {
		return nil, nil, err
	}
	for _, value := range typed {
		theirs, err := readClaudeCLISettings(value)
		if err != nil {
			return nil, nil, err
		}
		mergeClaudeSettingsMap(body, theirs)
	}
	text, err := json.Marshal(body)
	if err != nil {
		return nil, nil, err
	}
	file, cleanup, err := attachClaudeLaunchSettings(nil, text)
	if err != nil {
		return nil, nil, err
	}
	args, err = claudeLaunchArgs(args, file, "--settings")
	return args, cleanup, err
}

// claudePoolRoute is what leads a Claude Code with these variables to the pool,
// each with what is left of it: the daemon's address, or any that sr's headers
// go with, and its token and socket; the word that stands for a login on that
// socket; and a folder of sr's, where Claude Code would renew a login that the
// daemon renews too, which ends it. A gateway, a key or a folder of the person's
// own is none of these.
func claudePoolRoute(env map[string]string) map[string]string {
	route := map[string]string{}
	var own []string
	ours := claudeBaseURLAddresses(env["ANTHROPIC_BASE_URL"], codexProxyRootURL(localBaseURL())) || env["ANTHROPIC_AUTH_TOKEN"] == claudeProxyPlaceholderToken
	for _, line := range strings.Split(env["ANTHROPIC_CUSTOM_HEADERS"], "\n") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "x-subrouter-") {
			ours = true
		} else if strings.TrimSpace(line) != "" {
			own = append(own, line)
		}
	}
	if env["CLAUDE_CODE_OAUTH_TOKEN"] == claudeSocketPlaceholderToken {
		ours, route["CLAUDE_CODE_OAUTH_TOKEN"] = true, ""
	}
	if ours {
		route["ANTHROPIC_BASE_URL"], route["ANTHROPIC_AUTH_TOKEN"], route["ANTHROPIC_UNIX_SOCKET"] = "", "", ""
		route["ANTHROPIC_CUSTOM_HEADERS"] = strings.Join(own, "\n")
	}
	for _, name := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_CONFIG_DIR", "CLAUDE_SECURESTORAGE_CONFIG_DIR"} {
		if inside, err := filepath.Rel(storepath.StateDir(), env[name]); env[name] != "" && err == nil && filepath.IsLocal(inside) {
			route[name] = ""
		}
	}
	return route
}
