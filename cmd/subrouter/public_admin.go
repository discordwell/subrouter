package main

import "log/slog"

// warnPublicAdmin is the loud startup line an operator reading the journal
// cannot miss: the internet-facing listener now serves admin routes to named
// admin-role tokens (PATCHES §43.1). Without a public address there is no such
// listener, and the line says so rather than that admin is exposed.
func warnPublicAdmin(logger *slog.Logger, publicAddr string) {
	if publicAddr == "" {
		logger.Warn("public_admin is on in config.json but there is no public_listen: it has no effect")
		return
	}
	logger.Warn("PUBLIC ADMIN IS ON (public_admin in config.json): named admin-role access tokens are ADMIN on the public listener",
		"public_listen", publicAddr,
		"accepted", "named admin-role access tokens only",
		"refused", "loopback, tailnet identity",
		"logged", "every public admin request, by token name")
}
