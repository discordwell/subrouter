package main

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/term"
)

func (r srRunner) serverHeading(server srServerConfig) string {
	return fmt.Sprintf("Server: %s (%s)", server.Name, redactedServerURL(server.URL))
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}
