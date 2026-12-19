package accounts

import "strings"

// codexWorkspaceShortLen is how much of a ChatGPT workspace ID a view prints
// to tell two records of one login email apart.
const codexWorkspaceShortLen = 8

// InWorkspace is a's login email and, in parentheses, its ChatGPT workspace
// ID: "alice@example.com (workspace 1a2b3c4d)", the ID cut to its first
// eight characters unless full. It is the name a view prints for a record
// whose login email another record shares, one email's two workspaces
// (PATCHES §136). The login page shows the workspace's name, which no record
// stores, so the ID stands in for it. It is "" for a record with no
// workspace ID.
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
