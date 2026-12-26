package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"time"
	"unicode"
)

// drainCommand is `subrouter drain|resume|drain-status`: this machine's daemon, asked over its control.sock from a shell on it, with
// no token (PATCHES section 38.1). On a box: `sudo subrouter drain`.
func drainCommand(program, verb string, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 {
		usage := fmt.Sprintf("usage: %s drain|resume|drain-status", program)
		if !oneOf(args[0], "help", "-h", "--help") {
			return errors.New(usage)
		}
		fmt.Fprintln(stdout, usage)
		return nil
	}
	method := http.MethodPost
	if verb == "drain-status" {
		method = http.MethodGet
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := srRunner{program: program, out: stdout, errOut: stderr, client: http.DefaultClient}
	var status map[string]any
	answers, err := r.askDaemon(ctx, localDaemon(), method, "/_subrouter/"+verb, &status)
	switch {
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("only root and the daemon's own user may do this: sudo %s %s (%w)", program, verb, err)
	case err != nil:
		return fmt.Errorf("%s: %w", verb, err)
	case !answers:
		return fmt.Errorf("the daemon does not know %s", verb)
	}
	said, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, printable(string(said)))
	switch verb {
	case "drain":
		fmt.Fprintf(stderr, "drained: new sessions get 503 until `%s resume` or the next restart; sessions already running keep being served\n", program)
	case "resume":
		fmt.Fprintln(stderr, "resumed: new sessions are admitted again")
	}
	return nil
}

// printable is text without what could drive a terminal. Under sudo it is root's, and what answers is only the service's user: one
// escape sequence writes the clipboard.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || unicode.IsPrint(r) {
			return r
		}
		return -1
	}, text)
}
