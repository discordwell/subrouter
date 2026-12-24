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

const boxUsage = "usage: sr box\n" +
	"       sr box status <name>\n" +
	"       sr box add <name> --address <https://host:port> --pin <sha256> [--near <Tailscale address>]\n" +
	"              [--token-file <file|->] [--admin-token-file <file|->] [--shares-clients[=false]] [--keep-tokens]\n" +
	"       sr box remove <name>\n" +
	"To keep a box in config.json and send it nothing, make its token \"\" there. sr writes nothing to the file until it has one again."

func (r srRunner) box(ctx context.Context, args []string) error {
	usage := errors.New(boxUsage)
	switch {
	case len(args) == 0 || len(args) == 1 && (args[0] == "list" || args[0] == "ls"):
		return r.listBoxes(ctx)
	case len(args) == 1 && slices.Contains([]string{"help", "-h", "--help"}, args[0]):
		fmt.Fprintln(r.out, boxUsage)
		return nil
	case args[0] == "status" && len(args) == 2:
		box, err := r.resolveServer(args[1])
		if err != nil {
			return err
		}
		return r.serverStatusFor(ctx, box)
	case args[0] == "add":
		return r.addBox(ctx, args[1:], usage)
	case (args[0] == "remove" || args[0] == "rm") && len(args) == 2:
		return r.removeBox(ctx, args[1])
	}
	return usage
}

func (r srRunner) listBoxes(ctx context.Context) error {
	report, available, err := fetchSettings(r, ctx, true)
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
			lines = append(lines, fmt.Sprintf("%s has no second way in: over Tailscale it takes commands, and at its address %s.", name, ways.Address))
		case ways.Address == "":
			lines = append(lines, fmt.Sprintf("%s has no second way in: at its address it takes commands, and over Tailscale %s.", name, ways.Near))
		default:
			lines = append(lines, fmt.Sprintf("No command reaches %s: at its address %s, and over Tailscale %s.", name, ways.Address, ways.Near))
		}
	}
	return lines
}

func (r srRunner) addBox(ctx context.Context, args []string, usage error) error {
	flags := flag.NewFlagSet("box add", flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	address := flags.String("address", "", "where it is reached: https://host:port, its public address")
	pin := flags.String("pin", "", "the SHA-256 of its certificate: `subrouter fingerprint` there says it")
	near := flags.String("near", "", "its Tailscale address, which goes first while this machine is on the tailnet")
	token := flags.String("token-file", "", "a file with its token for turns, or - for standard input: subrouter token mint <this machine> --role peer, there")
	admin := flags.String("admin-token-file", "", "a file with its token for commands, or -: subrouter token mint <this machine> --role admin, there")
	shares := flags.Bool("shares-clients", false, "its client machines' tokens are good here too")
	keep := flags.Bool("keep-tokens", false, "with another address or pin: it is the same box, so the tokens stay")
	name, err := parseFlagsOneName(flags, args, usage)
	if err != nil {
		return err
	}
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if len(given) == 0 {
		return usage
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
			&box.Address: {"address", strings.TrimRight(strings.TrimSpace(*address), "/")}, &box.Pin: {"pin", strings.ToLower(strings.TrimSpace(*pin))}, &box.Near: {"near", strings.TrimSpace(*near)}} {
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

func waysOf(report proxy.SettingsReport, name string) map[string]proxy.BoxWays {
	for known, ways := range report.Ways {
		if strings.EqualFold(known, name) {
			return map[string]proxy.BoxWays{known: ways}
		}
	}
	return nil
}

func (r srRunner) removeBox(ctx context.Context, name string) error {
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
