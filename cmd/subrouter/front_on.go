//go:build subrouter_front

package main

const frontCarries = true

// The deploy scripts look for these words in a build and refuse it. The front
// goes live with the step that takes out what it replaces.
const forTests = "the build tag subrouter_front is for tests, not for a machine"
