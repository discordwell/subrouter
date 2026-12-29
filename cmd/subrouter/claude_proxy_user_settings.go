package main

import (
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/discordwell/subrouter/internal/agents/claude"
)

// A pooled launch points CLAUDE_CONFIG_DIR at a profile or proxy directory, so
// Claude Code reads that directory's settings.json as the user settings and
// never sees the user's own ~/.claude/settings.json: their hooks, permissions
// and status line would not apply, without a word. sr already hands Claude one
// private --settings file, so the user's settings ride in it.
//
// sr owns routing and credentials. The user's file can name the daemon's address
// and token, as sr setup writes them, or Bedrock, and those would send a pinned
// launch elsewhere, so every key in claude.RoutingEnvKeys is dropped from it, and
// so are these settings, which name another credential source.
var claudeProxyUserSettingsDropped = []string{
	"apiKeyHelper",
	"awsAuthRefresh",
	"awsCredentialExport",
	"gcpAuthRefresh",
	"forceLoginMethod",
	"forceLoginOrgUUID",
}

// claudeProxyUserSettingsEnv set to 0, false or off launches without the
// user's settings. Claude rejects a whole settings file when one field fails
// its schema (an invalid permissions block, for example), and the routing
// values share that file, so a broken user settings.json makes a routed launch
// fail with "Not logged in" until it is fixed or this is set.
const claudeProxyUserSettingsEnv = "SUBROUTER_CLAUDE_USER_SETTINGS"

func claudeUserSettingsOptedOut() bool {
	value := strings.TrimSpace(os.Getenv(claudeProxyUserSettingsEnv))
	return value == "0" || strings.EqualFold(value, "false") || strings.EqualFold(value, "off")
}

// claudeProxyUserSettingsPath is the user settings file that a launch through
// the srRunner store has to carry because its Claude Code would not read it, and
// "" otherwise:
//
//   - the user opted out (claudeProxyUserSettingsEnv);
//   - a hermetic store, which must never read the user's real Claude home (the
//     guard prepareClaudeProxySharedState uses);
//   - configDir "" (no profile selected): the child is launched without
//     CLAUDE_CONFIG_DIR, so it reads ~/.claude/settings.json itself, and a
//     second copy in --settings would double every hook;
//   - configDir is that home, or its settings.json is the user's file (a
//     hand-made symlink), for the same reason.
func claudeProxyUserSettingsPath(storeDir, configDir string) string {
	store := claude.DefaultStore()
	if claudeUserSettingsOptedOut() || filepath.Clean(storeDir) != filepath.Clean(store.Dir) ||
		strings.TrimSpace(store.SharedStateDir) == "" || strings.TrimSpace(configDir) == "" ||
		sameClaudePath(store.SharedStateDir, configDir) {
		return ""
	}
	userSettings := filepath.Join(store.SharedStateDir, "settings.json")
	if sameClaudePath(userSettings, claudeOwnSettingsPath(configDir)) {
		return ""
	}
	return userSettings
}

// sameClaudePath reports whether two paths name the same file or directory,
// following links; paths that do not both exist compare by their clean form.
func sameClaudePath(a, b string) bool {
	left, errLeft := os.Stat(a)
	right, errRight := os.Stat(b)
	if errLeft == nil && errRight == nil {
		return os.SameFile(left, right)
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func claudeOwnSettingsPath(configDir string) string {
	if strings.TrimSpace(configDir) == "" {
		return ""
	}
	return filepath.Join(configDir, "settings.json")
}

// claudeArgsChooseSettingSources reports whether the caller passed
// --setting-sources before the option terminator. That flag says which of the
// user, project and local sources load; flag settings load regardless, so
// carrying the user's settings in --settings would override a caller who left
// "user" out. Such a launch gets no user settings from sr.
func claudeArgsChooseSettingSources(args []string) bool {
	_, chosen := claudeArgsSettingSources(args)
	return chosen
}

// claudeArgsSettingSources returns the --setting-sources value the caller
// passed before the option terminator, and whether one was passed (an empty
// value -- no sources at all -- is still a choice).
func claudeArgsSettingSources(args []string) (string, bool) {
	for i, arg := range args {
		if arg == "--" {
			return "", false
		}
		if arg == "--setting-sources" {
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", true
		}
		if value, ok := strings.CutPrefix(arg, "--setting-sources="); ok {
			return value, true
		}
	}
	return "", false
}

// withClaudeUserSettings lays the launch settings, with the caller's --settings
// in them, over the user's settings file. A single value that the launch
// directory's own settings.json sets (a /config change made inside a pooled
// session) is left to that file, so the user's value does not hide it; objects
// and lists (hooks, permissions, enabledPlugins) are kept, because Claude
// combines those across files. A missing or unreadable user file leaves the
// launch settings as they were: a launch never depends on it.
func withClaudeUserSettings(launchBody []byte, userSettingsPath, ownSettingsPath string) ([]byte, error) {
	if strings.TrimSpace(userSettingsPath) == "" {
		return launchBody, nil
	}
	users, ok := readClaudeSettingsObject(userSettingsPath)
	if !ok {
		return launchBody, nil
	}
	if own, ok := readClaudeSettingsObject(ownSettingsPath); ok {
		for key, value := range own {
			switch value.(type) {
			case map[string]any, []any:
			default:
				delete(users, key)
			}
		}
	}
	return layClaudeLaunchSettings(users, launchBody)
}

// layClaudeLaunchSettings lays the launch settings over settings of the person's.
// Collections such as hooks keep both sides. A setting that names another
// credential source is dropped, and of the person's env every routing key,
// whether the launch sets it or not, and each key of the launch, in any letter
// case, as environment names on Windows have none.
func layClaudeLaunchSettings(under map[string]any, launchBody []byte) ([]byte, error) {
	var launch map[string]any
	if err := json.Unmarshal(launchBody, &launch); err != nil {
		return nil, err
	}
	for _, key := range claudeProxyUserSettingsDropped {
		delete(under, key)
	}
	env, _ := launch["env"].(map[string]any)
	if env == nil {
		env = map[string]any{}
	}
	owned := map[string]bool{}
	for _, key := range append(slices.Collect(maps.Keys(env)), claudeRoutingEnvKeys...) {
		owned[strings.ToUpper(key)] = true
	}
	underEnv, _ := under["env"].(map[string]any)
	for key, value := range underEnv {
		if !owned[strings.ToUpper(key)] {
			env[key] = value
		}
	}
	delete(under, "env")
	launch["env"] = env
	mergeClaudeSettingsMap(under, launch)
	return json.Marshal(under)
}

// withClaudeProxyMemoryDirectory grants a launch whose config directory links
// projects/ to the shared Claude home the resolved shared projects root, and
// names the shared root as Claude Code's memory root (upstream #484), so
// auto-memory writes under projects/<project>/memory follow the link without
// a symlink-escape prompt. The per-project layout is kept; Claude's
// autoMemoryDirectory would flatten every project into one directory.
func withClaudeProxyMemoryDirectory(body []byte, sharedDir string) ([]byte, error) {
	if sharedDir == "" {
		return body, nil
	}
	projects, err := filepath.EvalSymlinks(filepath.Join(sharedDir, "projects"))
	if err != nil {
		return nil, err
	}
	var settings map[string]any
	if err := json.Unmarshal(body, &settings); err != nil {
		return nil, err
	}
	permissions, _ := settings["permissions"].(map[string]any)
	if permissions == nil {
		permissions = map[string]any{}
		settings["permissions"] = permissions
	}
	mergeClaudeSettingsMap(permissions, map[string]any{"additionalDirectories": []any{projects}})
	// Claude Code derives one project-specific memory directory below this
	// root. This environment setting makes the root explicit while preserving
	// the per-project layout.
	env, _ := settings["env"].(map[string]any)
	if env == nil {
		env = map[string]any{}
		settings["env"] = env
	}
	env["CLAUDE_CODE_REMOTE_MEMORY_DIR"] = sharedDir
	return json.Marshal(settings)
}

// mergeClaudeSettingsMap merges src into dst: maps recursively, lists as a
// union that keeps dst's order, and any other value replaced by src's.
func mergeClaudeSettingsMap(dst, src map[string]any) {
	for key, value := range src {
		// These are individual command definitions, not collection maps.
		if key == "statusLine" {
			dst[key] = value
			continue
		}
		if srcMap, ok := value.(map[string]any); ok {
			if dstMap, ok := dst[key].(map[string]any); ok {
				mergeClaudeSettingsMap(dstMap, srcMap)
				continue
			}
		}
		if srcList, ok := value.([]any); ok {
			if dstList, ok := dst[key].([]any); ok {
				for _, item := range srcList {
					found := false
					for _, previous := range dstList {
						if reflect.DeepEqual(previous, item) {
							found = true
							break
						}
					}
					if !found {
						dstList = append(dstList, item)
					}
				}
				dst[key] = dstList
				continue
			}
		}
		dst[key] = value
	}
}

// keepClaudeTranscripts sets how many days Claude keeps its transcripts: the
// user's own number, or forever. Claude deletes older ones as it starts, 30 days
// unless told otherwise, and every profile shares one folder of them.
func keepClaudeTranscripts(launchBody []byte, configDir string) []byte {
	const days = "cleanupPeriodDays"
	var launch map[string]any
	if json.Unmarshal(launchBody, &launch) != nil || launch[days] != nil {
		return launchBody
	}
	launch[days] = 999999
	for _, dir := range []string{claude.DefaultStore().SharedStateDir, configDir} {
		if own, _ := readClaudeSettingsObject(claudeOwnSettingsPath(dir)); own[days] != nil {
			launch[days] = own[days]
		}
	}
	body, err := json.Marshal(launch)
	if err != nil {
		return launchBody
	}
	return body
}

func readClaudeSettingsObject(path string) (map[string]any, bool) {
	body, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("read Claude settings for launch", "path", path, "error", err)
		}
		return nil, false
	}
	var settings map[string]any
	if err := json.Unmarshal(body, &settings); err != nil || settings == nil {
		slog.Warn("ignore Claude settings for launch: not a JSON object", "path", path)
		return nil, false
	}
	return settings, true
}
