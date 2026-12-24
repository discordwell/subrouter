package main

import (
	"slices"
	"testing"
)

func TestMergeCommandEnvReplacesExistingValues(t *testing.T) {
	got := mergeCommandEnv(
		[]string{"PATH=/system", "HOME=/home", "KEEP=base"},
		[]string{"PATH=/chrome-shim:/system", "NEW=value"},
	)
	want := []string{"HOME=/home", "KEEP=base", "PATH=/chrome-shim:/system", "NEW=value"}
	if !slices.Equal(got, want) {
		t.Fatalf("mergeCommandEnv() = %#v, want %#v", got, want)
	}
}
