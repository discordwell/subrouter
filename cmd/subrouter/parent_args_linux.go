package main

import (
	"fmt"
	"os"
	"strings"
)

// parentArgs is the command line that started this process's parent.
func parentArgs() ([]string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", os.Getppid()))
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00"), err
}
