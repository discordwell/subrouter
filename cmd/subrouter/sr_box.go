package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/discordwell/subrouter/internal/accesstoken"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// `sr box` shows and changes the other machines that this one's daemon knows. Each has one record in config.json, for its turns
// and for commands:
//
//	sr box
//	sr box status <name>
//	sr box add <name> --address <https://host:port> --pin <sha256> [...]
//	sr box remove <name>
//
// `add` changes a box that is there already, and leaves what it is not told about. Tokens come from a file or standard input,
// never from the command line, and are never printed.

func (r srRunner) boxStatus(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return runServerHealth(ctx, r.out)
	}
	if len(args) != 1 {
		return r.usageError("box status")
	}
	box, err := r.resolveServer(args[0])
	if err != nil {
		return err
	}
	return r.serverStatusFor(ctx, box)
}

func (r srRunner) listBoxes(ctx context.Context) error {
	settings, _, _, _ := config.Load(daemonFolder())
	for _, one := range settings.SharedServers {
		next := "To work there: %s server use " + one.Name
		if strings.EqualFold(one.Name, settings.WorksOn) {
			next = "You work there. To end that: %s server use local"
		}
		fmt.Fprintf(r.out, "%s at %s is a shared server where you have a tenant's key. "+next+"\n", one.Name, redactedURL(one.Address), r.programOrSubrouter())
	}
	report, available, err := fetchSettings(r, ctx, true)
	if len(settings.SharedServers) > 0 && (err != nil || !available || len(report.Settings.Boxes) == 0) {
		return nil
	}
	if err != nil || !available {
		return r.noDaemonPage(err)
	}
	if len(report.Settings.Boxes) == 0 {
		fmt.Fprintf(r.out, "This machine knows no other box. To add one: %s box add <name> --address <https://host:port> --pin <sha256> --token-file <file|->\n", r.programOrSubrouter())
		return nil
	}
	table := tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "BOX\tADDRESS\tTAILSCALE\tTURNS\tCOMMANDS")
	yes := map[bool]string{true: "yes", false: "no token"}
	for _, box := range report.Settings.Boxes {
		commands := yes[box.AdminToken != ""]
		if ways, asked := report.Ways[box.Name]; asked && ways.Address != "" && ways.Near != "" {
			commands = "no way in"
		} else if asked && (ways.Address != "" || ways.Near != "") {
			commands = "one way in"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", box.Name, redactedURL(box.Address), orPlaceholder(box.Near, "-"), yes[box.Token != ""], commands)
	}
	if err := table.Flush(); err != nil {
		return err
	}
	for _, note := range boxNotes(report) {
		fmt.Fprintln(r.out, note)
	}
	return nil
}

// oneWayIn stands in the line on a box that takes commands by one of its two ways.
const oneWayIn = " has no second way in: "

// boxNotes names each way to a box that takes no command, when one that the record has should. While this machine is off the
// tailnet nobody can say of a Tailscale address whether it works.
func boxNotes(report proxy.SettingsReport) (lines []string) {
	for _, name := range slices.Sorted(maps.Keys(report.Ways)) {
		ways := report.Ways[name]
		near := ways.Near
		if near == proxy.NoNear || near == proxy.NotOnTailnet {
			near = ""
		}
		switch {
		case near == "" && ways.Address == "":
			continue
		case ways.Near == "":
			lines = append(lines, fmt.Sprintf("%s"+oneWayIn+"over Tailscale it takes commands, and at its address %s.", name, ways.Address))
		case ways.Address == "":
			lines = append(lines, fmt.Sprintf("%s"+oneWayIn+"at its address it takes commands, and over Tailscale %s.", name, ways.Near))
		default:
			lines = append(lines, fmt.Sprintf("No command reaches %s: at its address %s, and over Tailscale %s.", name, ways.Address, ways.Near))
		}
	}
	return lines
}

func (r srRunner) addBox(ctx context.Context, args []string) error {
	usage := r.usageError("box add")
	flags := optionsOf("box add")
	address := flags.String("address", "", "")
	flags.StringVar(address, "url", "", "")
	pin := flags.String("pin", "", "")
	near := flags.String("near", "", "")
	token := flags.String("token-file", "", "")
	admin := flags.String("admin-token-file", "", "")
	ssh := flags.String("ssh", "", "")
	shares := flags.Bool("shares-clients", false, "")
	keep := flags.Bool("keep-tokens", false, "")
	tenant := flags.String("tenant-key", "", "")
	if len(args) > 1 && strings.Contains(args[1], "://") { // sr remote add <name> <url>
		args = slices.Insert(slices.Clone(args), 1, "--url")
	}
	name, err := parseFlagsOneName(flags, args, usage)
	if err != nil {
		return err
	}
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if len(given) == 0 {
		return usage
	}
	given["address"] = given["address"] || given["url"]
	if given["tenant-key"] {
		return r.addSharedServer(name, *address, *tenant)
	}
	if *token == "-" && *admin == "-" {
		return errors.New("standard input holds one token: give the other in a file")
	}
	var tokens [2]config.Secret
	for i, file := range []string{*token, *admin} {
		if file != "" {
			secret, err := r.readTokenFile(file)
			if err != nil {
				return err
			}
			tokens[i] = config.Secret(secret)
		}
	}
	if tokens[1] != "" && !strings.HasPrefix(string(tokens[1]), accesstoken.Prefix) {
		return errors.New("a box takes commands from a named administrator's token alone (srk_...): subrouter token mint <this machine> --role admin, there")
	}
	added := false
	if err := changeSettings("", func(settings *config.Settings) error {
		i := slices.IndexFunc(settings.Boxes, func(b config.Box) bool { return strings.EqualFold(b.Name, name) })
		if added = i < 0; added {
			i, settings.Boxes = len(settings.Boxes), append(settings.Boxes, config.Box{Name: name})
		}
		box := &settings.Boxes[i]
		was := *box
		for field, value := range map[*string]struct{ flag, text string }{
			&box.Address: {"address", strings.TrimRight(strings.TrimSpace(*address), "/")}, &box.Pin: {"pin", strings.ToLower(strings.TrimSpace(*pin))}, &box.Near: {"near", strings.TrimSpace(*near)},
			&box.SSH: {"ssh", strings.TrimSpace(*ssh)}} {
			if given[value.flag] {
				*field = value.text
			}
		}
		if given["shares-clients"] {
			box.SharesClients = *shares
		}
		// A token was minted on one box. Whoever holds another address or certificate would be sent it.
		if (box.Address != was.Address || box.Pin != was.Pin) && !*keep && (was.Token != "" && tokens[0] == "" || was.AdminToken != "" && tokens[1] == "") {
			return fmt.Errorf("%s has tokens that were minted for another address or pin, and they would go to the new one. Nothing was changed. Give new ones (--token-file, --admin-token-file), or --keep-tokens if it is the same box and the pin was read on the box itself", name)
		}
		if tokens[0] != "" {
			box.Token = tokens[0]
		}
		if tokens[1] != "" {
			box.AdminToken = tokens[1]
		}
		return nil
	}); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "%s %s in %s. ", map[bool]string{true: "Added", false: "Changed"}[added], name, config.PathIn(daemonFolder()))
	report := r.sayWhenBoxesCount(ctx, "It counts")
	for _, note := range boxNotes(proxy.SettingsReport{Ways: maps.Collect(maps.All(waysOf(report, name)))}) {
		fmt.Fprintln(r.out, note)
	}
	return nil
}

// addSharedServer keeps the key of a tenant's place (config.SharedServer): the key itself, or a file that has it.
func (r srRunner) addSharedServer(name, address, key string) error {
	if !strings.HasPrefix(key, "srt_") {
		var err error
		if key, err = r.readTokenFile(key); err != nil {
			return err
		}
	}
	one := config.SharedServer{Name: name, Address: strings.TrimRight(strings.TrimSpace(address), "/"), Key: config.Secret(key)}
	return r.changeSharedServers(fmt.Sprintf("%s is kept, with your key for it. To work there and not on this machine: %[2]s server use %[1]s", name, r.programOrSubrouter()), func(settings *config.Settings) {
		if i := slices.IndexFunc(settings.SharedServers, func(o config.SharedServer) bool { return strings.EqualFold(o.Name, name) }); i >= 0 {
			if one.Address == "" {
				one.Address = settings.SharedServers[i].Address
			}
			settings.SharedServers[i] = one
			return
		}
		settings.SharedServers = append(settings.SharedServers, one)
	})
}

func (r srRunner) useSharedServer(_ context.Context, args []string) error {
	if len(args) != 1 {
		return r.usageError("server use")
	}
	server, shared := sharedServer(args[0])
	if !shared && !isLocalServerName(args[0]) {
		return fmt.Errorf("there is no shared server %q. A box needs no such word: this machine's daemon takes each chat to the box that serves it. For a server where you have a tenant's key: %s server add <name> --url <url> --tenant-key <key>", args[0], r.programOrSubrouter())
	}
	program := r.programOrSubrouter()
	done := fmt.Sprintf("%[1]s codex, %[1]s claude and the commands for accounts work on this machine.", program)
	if shared {
		done = fmt.Sprintf("%[1]s codex, %[1]s claude and the commands for accounts work on %[2]s from now on, with the accounts of your place there. To end that: %[1]s server use local", program, server.Name)
	}
	return r.changeSharedServers(done, func(settings *config.Settings) { settings.WorksOn = server.Name })
}

func (r srRunner) changeSharedServers(done string, change func(*config.Settings)) error {
	err := changeSettings("", func(settings *config.Settings) error { change(settings); return nil })
	if err == nil {
		fmt.Fprintln(r.out, done)
	}
	return err
}

func waysOf(report proxy.SettingsReport, name string) map[string]proxy.BoxWays {
	for known, ways := range report.Ways {
		if strings.EqualFold(known, name) {
			return map[string]proxy.BoxWays{known: ways}
		}
	}
	return nil
}

func (r srRunner) removeBox(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return r.usageError("box remove")
	}
	name := args[0]
	if _, shared := sharedServer(name); shared {
		return r.changeSharedServers("Removed "+name+". Your key for it is gone from this machine.", func(settings *config.Settings) {
			settings.SharedServers = slices.DeleteFunc(settings.SharedServers, func(o config.SharedServer) bool { return strings.EqualFold(o.Name, name) })
			if strings.EqualFold(settings.WorksOn, name) {
				settings.WorksOn = ""
			}
		})
	}
	if err := changeSettings("boxes."+name, func(settings *config.Settings) error {
		before := len(settings.Boxes)
		settings.Boxes = slices.DeleteFunc(settings.Boxes, func(b config.Box) bool { return strings.EqualFold(b.Name, name) })
		if len(settings.Boxes) == before && !config.HasSlip(daemonFolder(), name) {
			boxes, _ := r.boxes(ctx)
			return r.noBox(name, boxes)
		}
		return nil
	}); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Removed %s. ", name)
	r.sayWhenBoxesCount(ctx, "No turn and no command goes there any more")
	return nil
}

// sayWhenBoxesCount ends the answer to a change of the boxes, which the daemon that runs on config.json takes at once.
func (r srRunner) sayWhenBoxesCount(ctx context.Context, what string) proxy.SettingsReport {
	report, _, err := fetchSettings(r, ctx, true)
	if err != nil {
		fmt.Fprintf(r.out, "%s once the daemon runs.\n", what)
	} else {
		fmt.Fprintf(r.out, "%s within two seconds, without a restart.\n", what)
	}
	return report
}

// readTokenFile reads a token from a file, or from standard input for "-": one line of at most 4 KiB with no space. Neither the
// value nor the path is echoed, since a token that somebody pasted in place of the path would show.
func (r srRunner) readTokenFile(path string) (string, error) {
	in := r.in
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return "", errors.New("the token's file cannot be read. What stands there is the path of a file, or - for standard input")
		}
		defer file.Close()
		in = file
	}
	if in == nil {
		return "", errors.New("there is nothing on standard input")
	}
	body, err := io.ReadAll(io.LimitReader(in, 4<<10+1))
	token := strings.TrimSpace(string(body))
	if err != nil || token == "" || len(body) > 4<<10 || strings.IndexFunc(token, func(c rune) bool { return c <= ' ' || c >= 0x7f }) >= 0 {
		return "", errors.New("a token is one line without spaces, and what was read is none")
	}
	return token, nil
}

// redactedURL is a URL with any password it carries masked.
func redactedURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "(unparsable URL)"
	}
	return parsed.Redacted()
}
