package accounts

import (
	"slices"
	"strings"
)

// codexWorkspaceShortLen is how much of a ChatGPT workspace ID a view prints
// to tell two records of one login email apart.
const codexWorkspaceShortLen = 8

// InWorkspace is a's login email and, in parentheses, its ChatGPT workspace
// ID: "alice@example.com (workspace 1a2b3c4d)", the ID cut to its first
// eight characters unless full. It is the name a view prints for a record
// whose login email another record shares, one email's two workspaces. The
// login page shows the workspace's name, which no record stores, so the ID
// stands in for it. It is "" for a record with no workspace ID.
func (a StoredCodexAccount) InWorkspace(full bool) string {
	workspace := strings.TrimSpace(ExtractChatGPTAccountID(a.Auth))
	if workspace == "" {
		return ""
	}
	if !full && len(workspace) > codexWorkspaceShortLen {
		workspace = workspace[:codexWorkspaceShortLen]
	}
	return strings.TrimSpace(a.LoginEmail()) + " (workspace " + workspace + ")"
}

// CodexRecordsNamed is the one rule for which of records a name a person
// typed names in full, ignoring case and surrounding space. byKey is the records whose stored key it is, else, for a name with no "@"
// that does not start "apikey:", the API key it labels ("work" for
// "apikey:work"). byName is the others whose login email it is, the name
// views print for them (DisplayName), or their login email with their
// workspace (InWorkspace, short or whole). A fragment of any of those names
// none. FindStoredByName lets a stored key win, so every record keeps one
// name that selects it alone; attest-legacy's and enroll-isolated's --only
// refuse a name that byKey and byName both answer.
func CodexRecordsNamed(records []StoredCodexAccount, name string) (byKey, byName []int) {
	needle := strings.TrimSpace(name)
	if needle == "" {
		return nil, nil
	}
	keyed := func(key string) []int {
		var matches []int
		for index, record := range records {
			if strings.EqualFold(strings.TrimSpace(record.Email), key) {
				matches = append(matches, index)
			}
		}
		return matches
	}
	byKey = keyed(needle)
	if len(byKey) == 0 && !strings.HasPrefix(needle, "apikey:") && !strings.Contains(needle, "@") {
		byKey = keyed("apikey:" + needle)
	}
	for index, record := range records {
		if slices.Contains(byKey, index) {
			continue
		}
		for _, candidate := range []string{record.LoginEmail(), record.DisplayName(), record.InWorkspace(false), record.InWorkspace(true)} {
			if candidate = strings.TrimSpace(candidate); candidate != "" && strings.EqualFold(candidate, needle) {
				byName = append(byName, index)
				break
			}
		}
	}
	return byKey, byName
}

// CodexRecordNames is, by stored key, the name of each of records: name's
// answer and, only when another Codex OAuth record of records has that name
// too, the workspace that tells them apart: "alice@example.com (workspace
// 1a2b3c4d)", the whole workspace ID when two of them begin alike
// (InWorkspace). A record with no workspace ID keeps its name.
func CodexRecordNames(records []StoredCodexAccount, name func(StoredCodexAccount) string) map[string]string {
	names := make(map[string]string, len(records))
	sharing := map[string][]StoredCodexAccount{}
	for _, record := range records {
		names[record.Email] = name(record)
		if record.ProviderOrDefault() == ProviderCodex && !record.IsAPIKey() && record.Auth.Tokens != nil {
			lower := strings.ToLower(names[record.Email])
			sharing[lower] = append(sharing[lower], record)
		}
	}
	for _, same := range sharing {
		if len(same) < 2 {
			continue
		}
		short := map[string]int{}
		for _, record := range same {
			short[strings.ToLower(record.InWorkspace(false))]++
		}
		for _, record := range same {
			if name := record.InWorkspace(short[strings.ToLower(record.InWorkspace(false))] > 1); name != "" {
				names[record.Email] = name
			}
		}
	}
	return names
}
