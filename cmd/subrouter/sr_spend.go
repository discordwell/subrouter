package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/discordwell/subrouter/internal/proxy"
)

const (
	bedrockCostRoute    = "/_subrouter/bedrock-cost"
	azureCodexCostRoute = "/_subrouter/azure-codex-cost"
)

// printBedrockStatus appends a compact AWS Bedrock spend + rate-limit block to
// `sr` status. It stays silent on servers with no Bedrock activity (or old
// servers missing the endpoint) so it never clutters non-Bedrock status output.
func (r srRunner) printBedrockStatus(ctx context.Context, server srServerConfig) {
	var summary proxy.BedrockCostSummary
	if r.readServer(ctx, server, bedrockCostRoute, &summary) != nil || summary.Requests == 0 && summary.Throttled == 0 {
		return
	}
	fmt.Fprintln(r.out)
	fmt.Fprintf(r.out, "AWS Bedrock spend     today %s · 7d %s · 30d %s · all-time %s (%d req)\n",
		fmtUSD(summary.TodayUSD), fmtUSD(summary.Week7dUSD), fmtUSD(summary.Month30dUSD),
		fmtUSD(summary.TotalUSD), summary.Requests)
	limits := fmt.Sprintf("throttled(429) %d", summary.Throttled)
	if summary.Throttled > 0 && summary.LastThrottle != "" {
		limits += " · last " + summary.LastThrottle
	}
	fmt.Fprintf(r.out, "AWS Bedrock limits    %s\n", limits)
}

// spend reports AWS Bedrock spend tracked by the default Subrouter server.
func (r srRunner) spend(ctx context.Context) error {
	server, ok, err := r.selectedRemoteServer()
	if err != nil {
		return err
	}
	if !ok {
		server = localDaemon()
	}
	var summary proxy.BedrockCostSummary
	if err := r.readServer(ctx, server, bedrockCostRoute, &summary); err != nil {
		return err
	}

	fmt.Fprintf(r.out, "AWS Bedrock spend (server %s)\n", server.Name)
	fmt.Fprintf(r.out, "  today     %s\n", fmtUSD(summary.TodayUSD))
	fmt.Fprintf(r.out, "  last 7d   %s\n", fmtUSD(summary.Week7dUSD))
	fmt.Fprintf(r.out, "  last 30d  %s\n", fmtUSD(summary.Month30dUSD))
	fmt.Fprintf(r.out, "  all-time  %s   (%d requests)\n", fmtUSD(summary.TotalUSD), summary.Requests)
	fmt.Fprintf(r.out, "  tokens    %s in / %s out / %s cache-write / %s cache-read\n",
		tokenFigure(summary.InputTokens), tokenFigure(summary.OutputTokens),
		tokenFigure(summary.CacheWriteTokens), tokenFigure(summary.CacheReadTokens))
	if len(summary.ByModel) > 0 {
		fmt.Fprintln(r.out, "  by model:")
		models := make([]string, 0, len(summary.ByModel))
		for m := range summary.ByModel {
			models = append(models, m)
		}
		sort.Slice(models, func(i, j int) bool {
			if summary.ByModel[models[i]].TotalUSD != summary.ByModel[models[j]].TotalUSD {
				return summary.ByModel[models[i]].TotalUSD > summary.ByModel[models[j]].TotalUSD
			}
			return models[i] < models[j]
		})
		for _, m := range models {
			agg := summary.ByModel[m]
			fmt.Fprintf(r.out, "    %-26s %s  (%d req)\n", m, fmtUSD(agg.TotalUSD), agg.Requests)
		}
	}
	if summary.Throttled > 0 {
		when := summary.LastThrottle
		fmt.Fprintf(r.out, "  throttled %d request(s) (429); last %s — auto-bump requests a quota increase\n", summary.Throttled, when)
	}
	if summary.Requests == 0 {
		fmt.Fprintln(r.out, "  no Bedrock requests recorded yet")
	}
	return nil
}

// printAzureCodexStatus appends the Azure fallback's metered spend to `sr`
// status. The subscription pool is a flat cost and the Azure route is not, so
// the number that matters is what the fallback spent, and why it ran.
func (r srRunner) printAzureCodexStatus(ctx context.Context, server srServerConfig) {
	var summary proxy.AzureCodexCostSummary
	if r.readServer(ctx, server, azureCodexCostRoute, &summary) != nil || summary.Requests == 0 {
		return
	}
	fmt.Fprintln(r.out)
	fmt.Fprintf(r.out, "Azure Codex spend     today %s · 7d %s · 30d %s · all-time %s (%d req)\n",
		fmtUSD(summary.TodayUSD), fmtUSD(summary.Week7dUSD), fmtUSD(summary.Month30dUSD),
		fmtUSD(summary.TotalUSD), summary.Requests)
	cached := ""
	if summary.InputTokens > 0 {
		cached = fmt.Sprintf(" · cached %d%%", summary.CachedTokens*100/summary.InputTokens)
	}
	fmt.Fprintf(r.out, "Azure Codex tokens    in %s · out %s%s\n", tokenFigure(summary.InputTokens), tokenFigure(summary.OutputTokens), cached)
	if len(summary.ByReason) > 0 {
		reasons := make([]string, 0, len(summary.ByReason))
		for reason, count := range summary.ByReason {
			reasons = append(reasons, fmt.Sprintf("%s %d", reason, count))
		}
		sort.Strings(reasons)
		fmt.Fprintf(r.out, "Azure Codex reasons   %s\n", strings.Join(reasons, " · "))
	}
}

// fmtUSD is money that was spent, to the cent. A turn at Bedrock or Azure can cost less than one.
func fmtUSD(usd float64) string {
	if usd > 0 && usd < 0.01 {
		return fmt.Sprintf("$%.4f", usd)
	}
	return fmt.Sprintf("$%.2f", usd)
}
