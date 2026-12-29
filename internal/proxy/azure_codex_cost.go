package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/ledger"
	"github.com/discordwell/subrouter/internal/tokencount"
)

// azureCodexUsage holds the token counts an Azure Responses reply reports.
// Cached tokens are a subset of input tokens, so they are billed at the cached
// rate and subtracted from the uncached input below.
type azureCodexUsage struct {
	InputTokens      int `json:"input_tokens"`
	CachedTokens     int `json:"cached_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
	OutputTokens     int `json:"output_tokens"`
	ReasoningTokens  int `json:"reasoning_tokens"`
}

// costUSD prices one request. Tokens read from the cache and written to it are
// reported inside input_tokens, so charging both would double-count the cheapest
// part of a Codex turn, which is most of it once the fallback is sticky.
func (u azureCodexUsage) costUSD(model string) float64 {
	return estimatedUSD(model, ledger.Tokens{New: int64(max(u.InputTokens-u.CachedTokens-u.CacheWriteTokens, 0)), Read: int64(u.CachedTokens),
		Write5m: int64(u.CacheWriteTokens), Output: int64(u.OutputTokens)})
}

// azureCodexCostRecord is one JSONL line in the Azure cost log.
type azureCodexCostRecord struct {
	Timestamp  string          `json:"timestamp"`
	Endpoint   string          `json:"endpoint"`
	Model      string          `json:"model"`
	Deployment string          `json:"deployment"`
	Reason     string          `json:"reason"`
	Status     int             `json:"status"`
	Usage      azureCodexUsage `json:"usage"`
	CostUSD    float64         `json:"cost_usd_estimate"`
	DurationMs int64           `json:"duration_ms"`
}

var azureCodexCostMu sync.Mutex

func appendAzureCodexCostRecord(path string, record azureCodexCostRecord) {
	if strings.TrimSpace(path) == "" {
		return
	}
	line, err := json.Marshal(record)
	if err != nil {
		return
	}
	azureCodexCostMu.Lock()
	defer azureCodexCostMu.Unlock()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	_, _ = file.Write(append(line, '\n'))
}

// newAzureCodexCostBody records an Azure answer in the cost log at path once it is over, whichever
// path streams it, also when the client hung up early: a dropped stream still cost money.
func newAzureCodexCostBody(inner io.ReadCloser, path string, record azureCodexCostRecord, now func() time.Time) io.ReadCloser {
	if strings.TrimSpace(path) == "" {
		return inner
	}
	if now == nil {
		now = time.Now
	}
	started := now()
	return newTokenUsageBody(inner, "", func(answer tokencount.Answer, _, _ time.Time) {
		record.Timestamp = now().UTC().Format(time.RFC3339)
		record.DurationMs = now().Sub(started).Milliseconds()
		if answer.Known {
			record.Usage = azureCodexUsage{
				InputTokens:      int(answer.InputTokens),
				CachedTokens:     int(answer.CachedInputTokens),
				CacheWriteTokens: int(answer.CacheWriteInputTokens),
				OutputTokens:     int(answer.OutputTokens),
				ReasoningTokens:  int(answer.ReasoningOutputTokens),
			}
			if answer.Model != "" {
				record.Deployment = answer.Model
			}
		}
		// A deployment has any name that its owner gave it. Then the price is that of the model that was asked for.
		if record.CostUSD = record.Usage.costUSD(record.Deployment); record.CostUSD == 0 {
			record.CostUSD = record.Usage.costUSD(record.Model)
		}
		appendAzureCodexCostRecord(path, record)
	})
}

type AzureCodexModelCost struct {
	Requests     int     `json:"requests"`
	TotalUSD     float64 `json:"total_usd"`
	InputTokens  int64   `json:"input_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	OutputTokens int64   `json:"output_tokens"`
}

type AzureCodexCostSummary struct {
	Requests     int                            `json:"requests"`
	TotalUSD     float64                        `json:"total_usd"`
	TodayUSD     float64                        `json:"today_usd"`
	Week7dUSD    float64                        `json:"week_7d_usd"`
	Month30dUSD  float64                        `json:"month_30d_usd"`
	InputTokens  int64                          `json:"input_tokens"`
	CachedTokens int64                          `json:"cached_tokens"`
	OutputTokens int64                          `json:"output_tokens"`
	ByModel      map[string]AzureCodexModelCost `json:"by_model"`
	ByReason     map[string]int                 `json:"by_reason"`
}

func summarizeAzureCodexCost(path string) AzureCodexCostSummary {
	summary := AzureCodexCostSummary{
		ByModel:  map[string]AzureCodexModelCost{},
		ByReason: map[string]int{},
	}
	azureCodexCostMu.Lock()
	body, err := os.ReadFile(path)
	azureCodexCostMu.Unlock()
	if err != nil {
		return summary
	}
	now := time.Now()
	startToday := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var record azureCodexCostRecord
		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}
		summary.Requests++
		summary.TotalUSD += record.CostUSD
		summary.InputTokens += int64(record.Usage.InputTokens)
		summary.CachedTokens += int64(record.Usage.CachedTokens)
		summary.OutputTokens += int64(record.Usage.OutputTokens)
		if record.Reason != "" {
			summary.ByReason[record.Reason]++
		}
		if timestamp, err := time.Parse(time.RFC3339, record.Timestamp); err == nil {
			if timestamp.After(startToday) {
				summary.TodayUSD += record.CostUSD
			}
			if timestamp.After(now.AddDate(0, 0, -7)) {
				summary.Week7dUSD += record.CostUSD
			}
			if timestamp.After(now.AddDate(0, 0, -30)) {
				summary.Month30dUSD += record.CostUSD
			}
		}
		model := record.Deployment
		if model == "" {
			model = record.Model
		}
		agg := summary.ByModel[model]
		agg.Requests++
		agg.TotalUSD += record.CostUSD
		agg.InputTokens += int64(record.Usage.InputTokens)
		agg.CachedTokens += int64(record.Usage.CachedTokens)
		agg.OutputTokens += int64(record.Usage.OutputTokens)
		summary.ByModel[model] = agg
	}
	return summary
}

func (s Server) handleAzureCodexCost(w http.ResponseWriter, _ *http.Request) {
	path := ""
	if s.AzureCodex != nil {
		path = s.AzureCodex.CostLogPath
	}
	writeJSON(w, summarizeAzureCodexCost(path))
}
