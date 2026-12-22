//go:build subrouter_front

package main

import "log/slog"

const frontCarries = true

// The deploy scripts look for these words in a build and refuse it. The front
// goes live with the step that takes out what it replaces.
func init() { slog.Warn("the build tag subrouter_front is for tests, not for a machine") }
