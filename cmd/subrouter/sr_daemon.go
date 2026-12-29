package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

func followDaemonLogs(ctx context.Context, out io.Writer, errOut io.Writer) error {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		command = exec.CommandContext(
			ctx,
			"tail",
			"-n",
			"100",
			"-F",
			filepath.Join(home, "Library", "Logs", "subrouter.log"),
			filepath.Join(home, "Library", "Logs", "subrouter.err.log"),
		)
	case "linux":
		command = exec.CommandContext(
			ctx,
			"journalctl",
			"--user",
			"--unit",
			defaultSystemdServiceName,
			"--lines",
			"100",
			"--follow",
		)
	default:
		return fmt.Errorf("daemon logs are not supported on %s", runtime.GOOS)
	}
	command.Stdout = out
	command.Stderr = errOut
	return command.Run()
}
