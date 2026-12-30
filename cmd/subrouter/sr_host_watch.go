package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
)

// hostCheck is what one look at an attached host found.
type hostCheck struct {
	attachedHost
	err     error // it did not answer
	up      bool
	silent  string // why not
	version string
	tunnel  bool   // it runs
	ended   string // what became of its token, "" while that is good
}

func (r srRunner) checkHosts(ctx context.Context, hosts []attachedHost) []hostCheck {
	checks, own := make([]hostCheck, len(hosts)), map[string]accesstoken.Token{}
	known, _ := ownTokens().List()
	for _, t := range known {
		own[t.Name] = t // the last one of a name is the one that counts
	}
	var looking sync.WaitGroup
	for i, h := range hosts {
		looking.Go(func() {
			c := hostCheck{attachedHost: h, tunnel: h.Route == routeTunnel && hostTunnel(h.Host, "", "").runs()}
			var addresses, names []string
			for _, b := range h.Boxes {
				addresses, names = append(addresses, b.Address), append(names, b.Name)
			}
			out, err := overSSH(ctx, h.Host, hostPlacing+fmt.Sprintf(`v=$("$h/subrouter" version 2>/dev/null | cut -d' ' -f2); [ "$v" != devel ] || v="devel $(cat "$h/build")"; echo "version=$v"
echo "health=$(look http://127.0.0.1:%d/_subrouter/health)"
for a in %s; do ! look -k -o /dev/null "$a/_subrouter/health" || echo "reaches=$a"; done`, h.Port, quoted(addresses...)), nil)
			c.err, c.version = err, saidOnce(out, "version")
			c.up, c.silent = relaySays(saidOnce(out, "health"))
			if c.up && len(said(out, "reaches")) == 0 { // a relay notices only once a turn does not get through
				c.up, c.silent = false, "it does not reach "+orPlaceholder(strings.Join(names, " and "), "any box")
			}
			switch t := h.token(); {
			case t.Name == "":
				c.ended = "it has none"
			case t.By == "" && own[t.Name].StateAt(time.Now()) == accesstoken.StateRevoked:
				c.ended = t.Name + " was revoked"
			case time.Now().After(t.Ends):
				c.ended = t.Name + " ended on " + t.Ends.Local().Format("Jan 2")
			}
			checks[i] = c
		})
	}
	looking.Wait()
	return checks
}

func (r srRunner) hostStatus(ctx context.Context, args []string) error {
	if len(args) > 1 {
		return r.usageError("host status")
	}
	all, err := readHosts()
	if err != nil {
		return err
	}
	if len(args) == 1 {
		h, known := all.find(args[0])
		if !known {
			return fmt.Errorf("%s is not attached. To do that: %s host attach %[1]s", args[0], r.programOrSubrouter())
		}
		all.Hosts = []attachedHost{h}
	}
	if len(all.Hosts) == 0 {
		fmt.Fprintln(r.out, r.noHosts())
	}
	for i, c := range r.checkHosts(ctx, all.Hosts) {
		if i > 0 {
			fmt.Fprintln(r.out)
		}
		fmt.Fprintf(r.out, "%s: %s\n", c.Host, c.goesTo())
		if c.Route == routeTunnel {
			fmt.Fprintf(r.out, "  tunnel:  %s (%s)\n", map[bool]string{true: "running", false: "stopped"}[c.tunnel], hostTunnel(c.Host, "", "").called())
		}
		if c.err != nil {
			fmt.Fprintf(r.out, "  host:    %v\n", c.err)
		} else {
			fmt.Fprintf(r.out, "  sr:      %s\n  pool:    %s\n", orPlaceholder(c.version, "not there"), map[bool]string{true: "ok", false: "down: " + c.silent}[c.up])
		}
		if c.ended != "" {
			fmt.Fprintf(r.out, "  token:   %s. A new one: %s host attach %s\n", c.ended, r.programOrSubrouter(), c.Host)
		} else if c.Route == "" { // what is noted before it is made
			fmt.Fprintf(r.out, "  token:   it is not known whether %s was made and got there. A new one: %s host attach %s\n", c.token().Name, r.programOrSubrouter(), c.Host)
		} else {
			soon := ""
			if time.Until(c.token().Ends) < accesstoken.ExpiryWarning {
				soon = fmt.Sprintf(". A new one: %s host attach %s", r.programOrSubrouter(), c.Host)
			}
			fmt.Fprintf(r.out, "  token:   %s, good until %s%s\n", c.token().Name, c.token().Ends.Local().Format("Jan 2"), soon)
		}
	}
	return nil
}

func (r srRunner) noHosts() string {
	return "No machine is attached. To do that: " + r.programOrSubrouter() + " host attach <ssh-host>"
}

// pill is what stands beside a workspace, and its color. The words are upstream's.
func (c hostCheck) pill() (text, color string) {
	const good, bad, unknown = "#34C759", "#FF3B30", "#FF9F0A"
	var names []string
	for _, b := range c.Boxes {
		names = append(names, b.Name)
	}
	name := orPlaceholder(strings.Join(names, "+"), "pool")
	switch {
	case c.err != nil:
		return name + " ? host unreachable", unknown
	case c.ended != "":
		return name + " ✗ no token", bad
	case c.up && c.Route == routeTunnel:
		return name + " ✓ tunnel", good
	case c.up:
		return name + " ✓", good
	case c.Route == routeTunnel && !c.tunnel:
		return name + " ✗ tunnel stopped", bad
	}
	return name + " ✗ pool down", bad
}

func (r srRunner) hostWatch(ctx context.Context, args []string) error {
	flags := optionsOf("host watch")
	interval := flags.Duration("interval", time.Minute, "")
	once := flags.Bool("once", false, "")
	alone := flags.Bool("no-cmux", false, "")
	if err := parseFlagsNoPositionals(flags, args); err != nil {
		return err
	}
	if *interval < 10*time.Second {
		return errors.New("--interval is 10s at least")
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	beside := cmuxPills{}
	inCmux := !*alone && os.Getenv("CMUX_WORKSPACE_ID")+os.Getenv("CMUX_SOCKET_PATH") != ""
	if inCmux && !*once { // a pill of nobody who looks would say what nobody knows
		defer func() { _ = beside.show(context.WithoutCancel(ctx), nil) }()
	}
	for {
		all, err := readHosts()
		if err != nil {
			return err
		}
		checks := r.checkHosts(ctx, all.Hosts)
		if ctx.Err() != nil {
			return nil
		}
		heading := "Pool hosts · " + time.Now().Format("15:04:05")
		if !*once {
			heading += " · every " + interval.String()
		}
		if isTerminalWriter(r.out) {
			heading = "\033[H\033[2J" + heading
		}
		fmt.Fprintln(r.out, heading)
		if len(checks) == 0 {
			fmt.Fprintln(r.out, r.noHosts())
		}
		for _, c := range checks {
			route, text := orPlaceholder(c.Route, "halfway"), ""
			if text, _ = c.pill(); c.Route == routeTunnel {
				route += map[bool]string{true: " (running)", false: " (stopped)"}[c.tunnel]
			}
			if c.version != "" {
				text += " · sr " + c.version
			}
			fmt.Fprintf(r.out, "  %-12s %-20s %s\n", c.Host, route, text)
		}
		if inCmux {
			if err := beside.show(ctx, checks); err != nil {
				fmt.Fprintf(r.out, "cmux: %v\n", err)
			}
		}
		if *once {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(*interval):
		}
	}
}

// cmuxPills is what stands in cmux beside each workspace on an attached host, by its window and its ID.
type cmuxPills map[[2]string]string

func cmuxSays(ctx context.Context, into any, words ...string) error {
	out, err := exec.CommandContext(ctx, "cmux", words...).Output()
	if err == nil && into != nil {
		err = json.Unmarshal(out, into)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", strings.Join(words[:min(2, len(words))], " "), err)
	}
	return nil
}

// show has cmux say how each host stands, and asks it for a change alone.
func (pills cmuxPills) show(ctx context.Context, checks []hostCheck) error {
	const key = "sr-pool"
	type wanted struct{ text, color string }
	want := map[[2]string]wanted{}
	var windows []struct{ ID string }
	if len(checks) > 0 {
		if err := cmuxSays(ctx, &windows, "list-windows", "--json"); err != nil {
			return err
		}
	}
	bare := func(host string) string { return strings.ToLower(host[strings.LastIndex(host, "@")+1:]) } // me@devbox is devbox
	for _, window := range windows {
		var raw json.RawMessage
		if err := cmuxSays(ctx, &raw, "workspace", "list", "--json", "--window", window.ID); err != nil {
			return err
		}
		type workspace struct {
			ID     string
			Remote *struct{ Destination string }
		}
		var page struct{ Workspaces []workspace }
		if json.Unmarshal(raw, &page.Workspaces) != nil && json.Unmarshal(raw, &page) != nil {
			return errors.New("its list of workspaces cannot be read")
		}
		for _, w := range page.Workspaces {
			i := slices.IndexFunc(checks, func(c hostCheck) bool {
				return w.Remote != nil && w.Remote.Destination != "" && bare(w.Remote.Destination) == bare(c.Host)
			})
			if i >= 0 {
				text, color := checks[i].pill()
				want[[2]string{window.ID, w.ID}] = wanted{text, color}
			}
		}
	}
	for at, now := range want {
		if pills[at] == now.text {
			continue
		}
		pills[at] = "" // it may stand there from here on, whatever becomes of the command
		if err := cmuxSays(ctx, nil, "set-status", key, now.text, "--workspace", at[1], "--window", at[0], "--color", now.color); err != nil {
			return err
		}
		pills[at] = now.text
	}
	for at := range pills {
		if _, still := want[at]; !still {
			_ = cmuxSays(ctx, nil, "clear-status", key, "--workspace", at[1], "--window", at[0])
			delete(pills, at)
		}
	}
	return nil
}
