//go:build !edge && unix && !darwin && !linux

package edge

import (
	"errors"
	"os/exec"
)

func fence(string, string, int, bool, []string) (*exec.Cmd, error) {
	return nil, errors.New("only macOS and Linux have a fence here, so nothing runs")
}
