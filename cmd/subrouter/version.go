package main

import (
	"fmt"
	"io"
	"os"

	"github.com/discordwell/subrouter/internal/buildversion"
)

// versionOut is where `<program> version` prints; tests replace it.
var versionOut io.Writer = os.Stdout

func printVersion(w io.Writer, program string) {
	fmt.Fprintf(w, "%s %s\n", program, buildversion.Get())
}
