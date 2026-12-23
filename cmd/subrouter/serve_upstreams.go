package main

import (
	"net/url"

	"github.com/discordwell/subrouter/internal/proxy"
)

// serveUpstreams is the address of each provider.
type serveUpstreams struct {
	upstream                 *url.URL // for all of them, when it is set
	codexUpstream            *url.URL
	apiUpstream              *url.URL
	claudeUpstream           *url.URL
	kimiUpstream             *url.URL
	zaiUpstream              *url.URL
	openRouterUpstream       *url.URL
	deepSeekUpstream         *url.URL
	togetherUpstream         *url.URL
	fireworksUpstream        *url.URL
	openCodeZenUpstream      *url.URL
	grokUpstream             *url.URL
	grokSubscriptionUpstream *url.URL
	qwenUpstream             *url.URL
	qwenTokenUpstream        *url.URL
	qwenAnthropicUpstream    *url.URL
}

// readUpstreams reads the address of each provider.
func (w *worker) readUpstreams() (err error) {
	if *w.upstreamRaw != "" {
		var err error
		w.upstream, err = url.Parse(*w.upstreamRaw)
		if err != nil {
			return err
		}
	}
	w.codexUpstream, err = url.Parse(*w.codexUpstreamRaw)
	if err != nil {
		return err
	}
	w.apiUpstream, err = url.Parse(*w.apiUpstreamRaw)
	if err != nil {
		return err
	}
	w.claudeUpstream, err = url.Parse(*w.claudeUpstreamRaw)
	if err != nil {
		return err
	}
	w.kimiUpstream, err = url.Parse(*w.kimiUpstreamRaw)
	if err != nil {
		return err
	}
	w.zaiUpstream, err = url.Parse(*w.zaiUpstreamRaw)
	if err != nil {
		return err
	}
	w.openRouterUpstream, err = url.Parse(*w.openRouterUpstreamRaw)
	if err != nil {
		return err
	}
	w.deepSeekUpstream, err = url.Parse(*w.deepSeekUpstreamRaw)
	if err != nil {
		return err
	}
	w.togetherUpstream, err = url.Parse(*w.togetherUpstreamRaw)
	if err != nil {
		return err
	}
	w.fireworksUpstream, err = url.Parse(*w.fireworksUpstreamRaw)
	if err != nil {
		return err
	}
	w.openCodeZenUpstream, err = url.Parse(*w.openCodeZenUpstreamRaw)
	if err != nil {
		return err
	}
	w.grokUpstream, err = url.Parse(*w.grokUpstreamRaw)
	if err != nil {
		return err
	}
	w.grokSubscriptionUpstream, err = url.Parse(*w.grokSubscriptionUpstreamRaw)
	if err != nil {
		return err
	}
	w.qwenUpstream, err = url.Parse(*w.qwenUpstreamRaw)
	if err != nil {
		return err
	}
	w.qwenTokenUpstream, err = url.Parse(*w.qwenTokenUpstreamRaw)
	if err != nil {
		return err
	}
	w.qwenAnthropicUpstream, err = url.Parse(*w.qwenAnthropicUpstreamRaw)
	if err != nil {
		return err
	}
	declaredProviders := make([]proxy.OpenAICompatibleProvider, 0, len(w.openAICompatibleRaw))
	for _, raw := range w.openAICompatibleRaw {
		declared, parseErr := proxy.ParseOpenAICompatibleFlag(raw)
		if parseErr != nil {
			return parseErr
		}
		declaredProviders = append(declaredProviders, declared)
	}
	if err := proxy.ConfigureOpenAICompatibleProviders(declaredProviders); err != nil {
		return err
	}
	return nil
}
