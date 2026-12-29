package main

import (
	"cmp"
	"flag"
	"net/url"

	"github.com/discordwell/subrouter/internal/providers"
)

// serveUpstreams is the address of each provider.
type serveUpstreams struct {
	upstream          *url.URL // for all of them, when it is set
	codexUpstream     *url.URL
	apiUpstream       *url.URL
	claudeUpstream    *url.URL
	providerUpstreams providers.Set // the others', each by the name of its flag
}

// providerFlags defines a flag for the address behind each door of the table.
func providerFlags(flags *flag.FlagSet) map[string]*string {
	raw := map[string]*string{}
	for _, p := range providers.Table {
		for _, door := range p.Doors {
			raw[door.Path] = flags.String(door.Path+"-upstream", door.Key, "upstream base URL behind /"+door.Path)
			if name := door.Setting(true); door.Login != "" {
				raw[name] = flags.String(name+"-upstream", door.Login, "upstream base URL behind /"+door.Path+" for somebody who signed in")
			}
		}
	}
	return raw
}

// readUpstreams reads the address of each provider.
func (w *worker) readUpstreams() (err error) {
	if *w.upstreamRaw != "" {
		if w.upstream, err = url.Parse(*w.upstreamRaw); err != nil {
			return err
		}
	}
	w.providerUpstreams = providers.Set{}
	for name, raw := range w.providerUpstreamsRaw {
		if w.providerUpstreams[name], err = url.Parse(*raw); err != nil {
			return err
		}
	}
	var failed [3]error
	w.codexUpstream, failed[0] = url.Parse(*w.codexUpstreamRaw)
	w.apiUpstream, failed[1] = url.Parse(*w.apiUpstreamRaw)
	w.claudeUpstream, failed[2] = url.Parse(*w.claudeUpstreamRaw)
	if err := cmp.Or(failed[:]...); err != nil {
		return err
	}
	var declared []providers.Declared
	for _, raw := range w.openAICompatibleRaw {
		one, err := providers.ParseDeclared(raw)
		if err != nil {
			return err
		}
		declared = append(declared, one)
	}
	return providers.Declare(declared)
}
