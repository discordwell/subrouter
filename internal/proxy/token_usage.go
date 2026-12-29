package proxy

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/tailnet"
	"github.com/discordwell/subrouter/internal/tokencount"
	"github.com/discordwell/subrouter/session"
)

// Token usage accounting counts, per hour, how many tokens each client spent
// on each account and model. It reads only the usage block a provider reports
// at the end of a response; no prompt or completion text is kept, and the
// bytes delivered to the client are never changed or delayed.

// ClientNameHeader is the self-reported client name `sr` sends with every
// proxied request. It only labels usage rows; it grants nothing.
const ClientNameHeader = "X-Subrouter-Client"

const (
	tokenUsageRetention       = 30 * 24 * time.Hour
	tokenUsageDefaultSince    = 24 * time.Hour
	tokenUsageFlushInterval   = 3 * time.Minute
	tokenUsageMaxKeysPerHour  = 2000
	tokenUsageOverflowLabel   = "other"
	tokenUsageUnknownClient   = "unknown"
	tokenUsageFallbackAccount = "fallback"
	tokenUsageMaxClientLength = 64
	tokenUsageClientTTL       = 10 * time.Minute
	tokenUsageClientCacheN    = 1024
	tokenUsageWhoIsTimeout    = 3 * time.Second
	// tokenUsageMaxLabelKeys bounds the distinct stop reasons and error
	// statuses one row keeps.
	tokenUsageMaxLabelKeys = 16
	// tokenUsageSwitchWindow is how recent a session's previous turn must be
	// for a move to another account to count as a switch. Prompt caches
	// live minutes to an hour, so a session idle longer had nothing to lose.
	tokenUsageSwitchWindow = time.Hour
	// tokenUsageMaxSessions bounds the per-session account memory; past it
	// the least recently seen session is forgotten.
	tokenUsageMaxSessions = 20000
	// tokenUsageSessionAccounts is how many recent serving accounts each
	// (session, model) remembers. Concurrent requests of one session may
	// finish on different accounts; each account with a warm cache is kept
	// so that finishing out of order is not counted as a switch again.
	tokenUsageSessionAccounts = 4
	// tokenUsageMaxLabelLength bounds a stop reason label.
	tokenUsageMaxLabelLength = 48
)

// tokenUsageCountedRequest reports whether a request is a model turn worth
// counting. Catalog polls, token counting, and other side endpoints would
// otherwise swamp the request counts.
func tokenUsageCountedRequest(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	path = strings.TrimRight(path, "/")
	for _, suffix := range []string{"/responses", "/responses/compact", "/messages", "/chat/completions"} {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}

// tokenUsageBody wraps a response body and hands on what it used, once, when the
// body ends or is closed. Reads pass through untouched; the body notes when
// its first byte arrived and when it ended.
type tokenUsageBody struct {
	io.ReadCloser
	reader    *tokencount.Body
	record    func(answer tokencount.Answer, firstByte, finished time.Time)
	firstByte time.Time
	once      sync.Once
}

func newTokenUsageBody(inner io.ReadCloser, contentType string, record func(answer tokencount.Answer, firstByte, finished time.Time)) io.ReadCloser {
	return &tokenUsageBody{ReadCloser: inner, reader: tokencount.NewBody(contentType), record: record}
}

func (b *tokenUsageBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		if b.firstByte.IsZero() {
			b.firstByte = time.Now()
		}
		b.reader.Write(p[:n])
	}
	if err == io.EOF {
		b.finish()
	}
	return n, err
}

func (b *tokenUsageBody) Close() error {
	err := b.ReadCloser.Close()
	b.finish()
	return err
}

func (b *tokenUsageBody) finish() {
	b.once.Do(func() { b.record(b.reader.Finish(), b.firstByte, time.Now()) })
}

// TokenUsageLatencyBoundsMs are the upper bounds, in milliseconds, of the
// latency histogram buckets in a row's ttfb_ms_buckets and
// duration_ms_buckets. The last bucket, past the final bound, has no upper
// bound. A row's bucket slice drops trailing empty buckets.
var TokenUsageLatencyBoundsMs = [...]int64{250, 500, 1000, 2000, 4000, 8000, 16000, 32000, 64000, 128000, 256000}

// tokenUsageLatency is one elapsed time as a row's four latency fields have it.
func tokenUsageLatency(elapsed time.Duration) (count, sumMs, maxMs int64, buckets []int64) {
	ms := max(elapsed.Milliseconds(), 0)
	bucket := sort.Search(len(TokenUsageLatencyBoundsMs), func(i int) bool { return ms <= TokenUsageLatencyBoundsMs[i] })
	buckets = make([]int64, bucket+1)
	buckets[bucket] = 1
	return 1, ms, ms, buckets
}

// addTokenUsageBuckets adds src into dst, which it never shares with src.
func addTokenUsageBuckets(dst, src []int64) []int64 {
	if len(dst) < len(src) {
		dst = append(slices.Clone(dst), make([]int64, len(src)-len(dst))...)
	}
	for i, count := range src {
		dst[i] += count
	}
	return dst
}

// TokenUsageRow is one aggregated row, both on disk and in the endpoint.
// Fields after reasoning_output_tokens are omitted when zero, so rows from
// before they existed and rows that never saw them read the same.
type TokenUsageRow struct {
	// Hour is empty in a row that adds up several (?by=client), from
	// FirstHour to LastHour.
	Hour                 string `json:"hour,omitempty"`
	FirstHour            string `json:"first_hour,omitempty"`
	LastHour             string `json:"last_hour,omitempty"`
	Provider             string `json:"provider"`
	AccountID            string `json:"account_id"`
	Model                string `json:"model"`
	Client               string `json:"client"`
	Requests             int64  `json:"requests"`
	RequestsWithoutUsage int64  `json:"requests_without_usage"`
	tokencount.Usage
	// CacheRebuilds counts, by cause, the turns that wrote more of the
	// prompt cache than they read (tokenUsageRebuildCauses), and
	// CacheRebuildWriteTokens those turns' cache writes.
	CacheRebuilds           map[string]int64 `json:"cache_rebuilds,omitempty"`
	CacheRebuildWriteTokens map[string]int64 `json:"cache_rebuild_write_tokens,omitempty"`
	// AccountSwitches counts turns served by an account outside the set of
	// accounts that served the same (session, model) within
	// tokenUsageSwitchWindow, so they could not read a warm prompt cache.
	// AccountSwitchInputTokens is the cold part of those turns' input (input
	// minus cache reads). AccountSwitchesInRequest is the part a
	// retry layer caused mid-request (failover after the placed account
	// failed); the rest were moved at placement (eviction, rebalance, a
	// reconnect after a failed turn).
	AccountSwitches          int64 `json:"account_switches,omitempty"`
	AccountSwitchInputTokens int64 `json:"account_switch_input_tokens,omitempty"`
	AccountSwitchesInRequest int64 `json:"account_switches_in_request,omitempty"`
	// Time to the first response body byte, and to the end of the body (or
	// of the WebSocket turn), from when the request arrived.
	TTFBCount         int64   `json:"ttfb_count,omitempty"`
	TTFBMsSum         int64   `json:"ttfb_ms_sum,omitempty"`
	TTFBMsMax         int64   `json:"ttfb_ms_max,omitempty"`
	TTFBMsBuckets     []int64 `json:"ttfb_ms_buckets,omitempty"`
	DurationCount     int64   `json:"duration_count,omitempty"`
	DurationMsSum     int64   `json:"duration_ms_sum,omitempty"`
	DurationMsMax     int64   `json:"duration_ms_max,omitempty"`
	DurationMsBuckets []int64 `json:"duration_ms_buckets,omitempty"`
	// StopReasons counts turns by the provider's stop or finish reason.
	StopReasons map[string]int64 `json:"stop_reasons,omitempty"`
	// UpstreamErrors counts model requests whose final upstream response was
	// not 2xx, by status. Those requests are not in requests.
	UpstreamErrors map[string]int64 `json:"upstream_errors,omitempty"`
}

type tokenUsageKey struct {
	Hour      int64
	Provider  string
	AccountID string
	Model     string
	Client    string
}

// add adds other's counts, and leaves whose they are.
func (r *TokenUsageRow) add(other TokenUsageRow) {
	r.Requests += other.Requests
	r.RequestsWithoutUsage += other.RequestsWithoutUsage
	r.Usage.Add(other.Usage)
	r.CacheRebuilds = addTokenUsageLabelCounts(r.CacheRebuilds, other.CacheRebuilds)
	r.CacheRebuildWriteTokens = addTokenUsageLabelCounts(r.CacheRebuildWriteTokens, other.CacheRebuildWriteTokens)
	r.AccountSwitches += other.AccountSwitches
	r.AccountSwitchInputTokens += other.AccountSwitchInputTokens
	r.AccountSwitchesInRequest += other.AccountSwitchesInRequest
	r.TTFBCount += other.TTFBCount
	r.TTFBMsSum += other.TTFBMsSum
	r.TTFBMsMax = max(r.TTFBMsMax, other.TTFBMsMax)
	r.TTFBMsBuckets = addTokenUsageBuckets(r.TTFBMsBuckets, other.TTFBMsBuckets)
	r.DurationCount += other.DurationCount
	r.DurationMsSum += other.DurationMsSum
	r.DurationMsMax = max(r.DurationMsMax, other.DurationMsMax)
	r.DurationMsBuckets = addTokenUsageBuckets(r.DurationMsBuckets, other.DurationMsBuckets)
	r.StopReasons = addTokenUsageLabelCounts(r.StopReasons, other.StopReasons)
	r.UpstreamErrors = addTokenUsageLabelCounts(r.UpstreamErrors, other.UpstreamErrors)
}

// of names whose counts r is.
func (r TokenUsageRow) of(key tokenUsageKey) TokenUsageRow {
	if r.Hour = ""; key.Hour != 0 {
		r.Hour = time.Unix(key.Hour, 0).UTC().Format(time.RFC3339)
	}
	r.Provider, r.AccountID, r.Model, r.Client = key.Provider, key.AccountID, key.Model, key.Client
	return r
}

func (r TokenUsageRow) key() (tokenUsageKey, bool) {
	hour, err := time.Parse(time.RFC3339, r.Hour)
	return tokenUsageKey{Hour: hour.UTC().Truncate(time.Hour).Unix(), Provider: r.Provider, AccountID: r.AccountID, Model: r.Model, Client: r.Client}, err == nil
}

// addTokenUsageLabelCounts adds src into dst, which it allocates when needed
// and never shares with src. Past tokenUsageMaxLabelKeys distinct labels,
// new ones count under "other", so a row stays small.
func addTokenUsageLabelCounts(dst, src map[string]int64) map[string]int64 {
	for label, count := range src {
		if count == 0 {
			continue
		}
		if dst == nil {
			dst = map[string]int64{}
		}
		if _, exists := dst[label]; !exists {
			// Reserve one slot for overflow. Older snapshots may already contain
			// the full label budget without an "other" bucket; fold one label
			// into that bucket before admitting another key.
			if _, hasOther := dst[tokenUsageOverflowLabel]; !hasOther && len(dst) >= tokenUsageMaxLabelKeys {
				for existing, existingCount := range dst {
					if existing != tokenUsageOverflowLabel {
						dst[tokenUsageOverflowLabel] = existingCount
						delete(dst, existing)
						break
					}
				}
			}
			if len(dst) >= tokenUsageMaxLabelKeys-1 {
				label = tokenUsageOverflowLabel
			}
		}
		dst[label] += count
	}
	return dst
}

// TokenUsageWhoIs resolves a tailnet peer; *tailnet.Resolver satisfies it.
type TokenUsageWhoIs interface {
	Lookup(ctx context.Context, remoteAddr string) (tailnet.Identity, bool)
}

// TokenUsageRecorder aggregates usage per hour and persists it.
//
// The file holds delta rows: each flush appends what changed since the last
// one, and loading sums them. Appending deltas, rather than rewriting totals,
// keeps two overlapping workers (an old one draining while a new one starts)
// from overwriting each other. The file is compacted to one row per key, and
// pruned to 30 days, at startup and on every hour rollover.
type TokenUsageRecorder struct {
	path  string
	now   func() time.Time
	whois TokenUsageWhoIs

	mu    sync.Mutex
	hours map[int64]*tokenUsageHour

	fileMu           sync.Mutex
	lastCompactedHr  int64
	clientCacheMu    sync.Mutex
	clientCache      map[string]tokenUsageClientEntry
	flushLoopStarted sync.Once

	// sessions remembers, under mu, the accounts that recently served each
	// (session, model), so a turn on an account outside that set counts as
	// a switch. It is process memory only: the first turn after a restart is
	// never a switch.
	sessions *tokenUsageLRU[tokenUsageSessionEntry]
	// threads remembers, under mu, each thread's latest turn, to name the
	// cause of a cache rebuild (PATCHES §119). Process memory only, like
	// sessions.
	threads *tokenUsageLRU[tokenUsageThread]
	// tokenomics is the last tokenomics block per account, recomputed at
	// most once a minute (PATCHES §119).
	tokenomics tokenomicsCache
}

// tokenUsageSessionEntry is one (session, model)'s recent serving accounts.
type tokenUsageSessionEntry struct {
	accounts [tokenUsageSessionAccounts]tokenUsageServedAccount
	count    int
}

type tokenUsageServedAccount struct {
	account string
	seen    time.Time
}

// TokenUsageRecorderOption configures NewTokenUsageRecorder.
type TokenUsageRecorderOption func(*TokenUsageRecorder)

// tokenUsageTurn is what one finished request adds besides its token counts.
type tokenUsageTurn struct {
	// sessionKey names the session across turns; empty skips switch
	// accounting.
	sessionKey string
	// sessionModel is the pool model the turn's prompt cache belongs to;
	// the row's model when empty.
	sessionModel string
	// placedAccountID is the account placement picked for the request,
	// before any retry layer ran. A served account that differs from it
	// means the switch happened mid-request.
	placedAccountID string
	// agentID names the subagent the turn belongs to (claudeSubagentID),
	// "" for a main thread; with sessionKey it names the turn's thread.
	agentID string
	// requestedModel is the model the client asked for, before any rewrite.
	requestedModel string
	ttfb           time.Duration
	ttfbOK         bool
	duration       time.Duration
	durationOK     bool
	stopReason     string
	// errorStatus, when non-zero, records an upstream error response
	// instead of a turn.
	errorStatus int
}

// tokenUsageSessionKey joins what identifies a session across turns.
func tokenUsageSessionKey(provider accounts.Provider, agentType, sessionID string) string {
	if strings.TrimSpace(sessionID) == "" {
		return ""
	}
	if provider == "" {
		// Legacy Codex accounts carry no provider; the HTTP path names it.
		provider = accounts.ProviderCodex
	}
	return string(provider) + "\x00" + agentType + "\x00" + sessionID
}

type tokenUsageHour struct {
	// total is everything this process counted in the hour; its size is
	// what the per-hour key cap bounds. pending is the part not yet written.
	total   map[tokenUsageKey]TokenUsageRow
	pending map[tokenUsageKey]TokenUsageRow
}

type tokenUsageClientEntry struct {
	name    string
	expires time.Time
}

// NewTokenUsageRecorder loads (and compacts) the usage log at path. An empty
// path keeps usage in memory only.
func NewTokenUsageRecorder(path string, whois TokenUsageWhoIs, options ...TokenUsageRecorderOption) *TokenUsageRecorder {
	recorder := &TokenUsageRecorder{
		path:        strings.TrimSpace(path),
		now:         time.Now,
		whois:       whois,
		hours:       map[int64]*tokenUsageHour{},
		clientCache: map[string]tokenUsageClientEntry{},
		sessions:    newTokenUsageLRU[tokenUsageSessionEntry](tokenUsageMaxSessions),
		threads:     newTokenUsageLRU[tokenUsageThread](tokenUsageMaxSessions),
	}
	for _, option := range options {
		option(recorder)
	}
	if recorder.path != "" {
		if err := recorder.compact(); err != nil && !errors.Is(err, os.ErrNotExist) {
			// A damaged log must not keep the proxy from starting; usage is
			// observability, not routing state.
			slog.Warn("token usage log could not be compacted", "path", recorder.path, "error", err)
		}
	}
	return recorder
}

func (t *TokenUsageRecorder) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// Record counts one finished request. A request whose usage could not be read
// still counts, in requests and in requests_without_usage, so missing data is
// visible instead of looking like a zero-token request.
func (t *TokenUsageRecorder) Record(provider, accountID, model, client string, usage tokencount.Usage, ok bool) {
	t.recordTurn(provider, accountID, model, client, usage, ok, tokenUsageTurn{})
}

func (t *TokenUsageRecorder) recordTurn(provider, accountID, model, client string, usage tokencount.Usage, ok bool, turn tokenUsageTurn) {
	if t == nil {
		return
	}
	var counts TokenUsageRow
	if turn.errorStatus != 0 {
		counts.UpstreamErrors = map[string]int64{strconv.Itoa(turn.errorStatus): 1}
	} else {
		counts.Requests = 1
		if ok {
			counts.Usage = usage
		} else {
			counts.RequestsWithoutUsage = 1
		}
		if turn.ttfbOK {
			counts.TTFBCount, counts.TTFBMsSum, counts.TTFBMsMax, counts.TTFBMsBuckets = tokenUsageLatency(turn.ttfb)
		}
		if turn.durationOK {
			counts.DurationCount, counts.DurationMsSum, counts.DurationMsMax, counts.DurationMsBuckets = tokenUsageLatency(turn.duration)
		}
		if reason := tokenUsageReasonLabel(turn.stopReason); reason != "" {
			counts.StopReasons = map[string]int64{reason: 1}
		}
	}
	now := t.clock()
	servedModel := tokenUsageLabel(strings.ToLower(model), "unknown")
	key := tokenUsageKey{
		Hour:      now.UTC().Truncate(time.Hour).Unix(),
		Provider:  tokenUsageLabel(provider, "unknown"),
		AccountID: tokenUsageLabel(accountID, "unknown"),
		Model:     servedModel,
		Client:    tokenUsageLabel(client, tokenUsageUnknownClient),
	}
	if ok && usage.Fast {
		key.Model += models.FastSuffix
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// A turn the fallback chain answered has no subscription account and no
	// cache on one, so it neither counts nor joins the session's set.
	if turn.errorStatus == 0 && turn.sessionKey != "" && key.AccountID != tokenUsageFallbackAccount &&
		t.noteSessionAccountLocked(tokenUsageSessionModelKey(turn.sessionKey, turn.sessionModel, servedModel), key.AccountID, now) {
		counts.AccountSwitches = 1
		// The cold part: what the new account could not read from cache.
		counts.AccountSwitchInputTokens = max(counts.InputTokens-counts.CachedInputTokens, 0)
		if placed := strings.TrimSpace(turn.placedAccountID); placed != "" && tokenUsageLabel(placed, "unknown") != key.AccountID {
			counts.AccountSwitchesInRequest = 1
		}
	}
	if turn.errorStatus == 0 {
		started := now
		if turn.durationOK {
			started = now.Add(-turn.duration)
		}
		this := tokenUsageThread{started: started, account: key.AccountID, servedModel: servedModel,
			requestedModel: strings.ToLower(strings.TrimSpace(turn.requestedModel))}
		if cause := t.noteThreadLocked(turn, this, usage, ok); cause != "" {
			counts.CacheRebuilds = map[string]int64{cause: 1}
			counts.CacheRebuildWriteTokens = map[string]int64{cause: usage.CacheWriteInputTokens}
		}
	}
	hour := t.hours[key.Hour]
	if hour == nil {
		hour = &tokenUsageHour{total: map[tokenUsageKey]TokenUsageRow{}, pending: map[tokenUsageKey]TokenUsageRow{}}
		t.hours[key.Hour] = hour
		if t.path == "" {
			// Without a log, memory is the only store: keep it to the
			// retention window.
			cutoff := key.Hour - int64(tokenUsageRetention/time.Second)
			for hourStart := range t.hours {
				if hourStart < cutoff {
					delete(t.hours, hourStart)
				}
			}
		}
	}
	if _, exists := hour.total[key]; !exists && len(hour.total) >= tokenUsageMaxKeysPerHour {
		// Past the cap, new model/client combinations share one row per
		// account, so a flood of distinct labels cannot grow memory.
		key.Model = tokenUsageOverflowLabel
		key.Client = tokenUsageOverflowLabel
	}
	total := hour.total[key]
	total.add(counts)
	hour.total[key] = total
	pending := hour.pending[key]
	pending.add(counts)
	hour.pending[key] = pending
}

// tokenUsageSessionModelKey scopes a session key to one model, since each
// model keeps its own prompt cache.
func tokenUsageSessionModelKey(sessionKey, sessionModel, rowModel string) string {
	model := strings.ToLower(strings.TrimSpace(sessionModel))
	if model == "" {
		model = rowModel
	}
	return sessionKey + "\x00" + model
}

// noteSessionAccountLocked records that account served a turn of the
// (session, model) and reports whether that is a switch: the key has other
// accounts that served it within tokenUsageSwitchWindow, and this account is
// not among them. The caller holds mu. Every step is constant time.
func (t *TokenUsageRecorder) noteSessionAccountLocked(key, account string, now time.Time) bool {
	entry := t.sessions.get(key)
	if entry == nil {
		added := tokenUsageSessionEntry{count: 1}
		added.accounts[0] = tokenUsageServedAccount{account: account, seen: now}
		t.sessions.put(key, added)
		return false
	}
	warm, known, oldest := false, -1, 0
	for index := range entry.count {
		served := entry.accounts[index]
		if now.Sub(served.seen) <= tokenUsageSwitchWindow {
			warm = true
		}
		if served.account == account {
			known = index
		}
		if served.seen.Before(entry.accounts[oldest].seen) {
			oldest = index
		}
	}
	switched := warm && (known < 0 || now.Sub(entry.accounts[known].seen) > tokenUsageSwitchWindow)
	switch {
	case known >= 0:
		// Out-of-order finishes must not move the time backwards.
		if now.After(entry.accounts[known].seen) {
			entry.accounts[known].seen = now
		}
	case entry.count < tokenUsageSessionAccounts:
		entry.accounts[entry.count] = tokenUsageServedAccount{account: account, seen: now}
		entry.count++
	default:
		entry.accounts[oldest] = tokenUsageServedAccount{account: account, seen: now}
	}
	return switched
}

// tokenUsageTrackedSession reports whether a request's session id names a
// session that lasts across turns. An id taken from Idempotency-Key, or the
// connection hash session.ExtractID falls back to, is new on every request,
// so tracking it would only fill the session memory.
func tokenUsageTrackedSession(r *http.Request, sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || session.Unnamed(sessionID) {
		return false
	}
	if r != nil {
		// ExtractID reads Idempotency-Key ahead of the query and the body, so
		// an id equal to it is the one-shot key, not a session.
		if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" && (key == sessionID || session.CanonicalThreadID(key) == sessionID) {
			return false
		}
	}
	return true
}

// tokenUsageReasonLabel normalizes a provider stop reason for a row: lower
// case, at most tokenUsageMaxLabelLength characters from [a-z0-9._:-], and
// "other" for anything else, so a row never carries free text.
func tokenUsageReasonLabel(reason string) string {
	reason = strings.ToLower(strings.TrimSpace(reason))
	if reason == "" {
		return ""
	}
	if len(reason) > tokenUsageMaxLabelLength {
		return tokenUsageOverflowLabel
	}
	for _, r := range reason {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == ':', r == '-':
		default:
			return tokenUsageOverflowLabel
		}
	}
	return reason
}

func tokenUsageLabel(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	if len(value) > 128 {
		value = value[:128]
	}
	return value
}

// Flush appends pending deltas to the log, then compacts once per hour. It is
// safe to call concurrently and from shutdown.
func (t *TokenUsageRecorder) Flush() error {
	if t == nil || t.path == "" {
		return nil
	}
	now := t.clock().UTC()
	currentHour := now.Truncate(time.Hour).Unix()
	t.mu.Lock()
	var rows []TokenUsageRow
	for hourStart, hour := range t.hours {
		for key, counts := range hour.pending {
			rows = append(rows, counts.of(key))
		}
		hour.pending = map[tokenUsageKey]TokenUsageRow{}
		// Keep the previous hour's key set so the cap still applies to
		// requests that finish just after the rollover.
		if hourStart < currentHour-int64(time.Hour/time.Second) {
			delete(t.hours, hourStart)
		}
	}
	t.mu.Unlock()
	if err := t.appendRows(rows); err != nil {
		t.restorePending(rows)
		return err
	}
	t.fileMu.Lock()
	needsCompaction := t.lastCompactedHr != currentHour
	t.fileMu.Unlock()
	if needsCompaction {
		return t.compact()
	}
	return nil
}

// restorePending puts rows that failed to write back into pending so the
// next flush retries them.
func (t *TokenUsageRecorder) restorePending(rows []TokenUsageRow) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, row := range rows {
		key, ok := row.key()
		if !ok {
			continue
		}
		hour := t.hours[key.Hour]
		if hour == nil {
			hour = &tokenUsageHour{total: map[tokenUsageKey]TokenUsageRow{}, pending: map[tokenUsageKey]TokenUsageRow{}}
			t.hours[key.Hour] = hour
		}
		pending := hour.pending[key]
		pending.add(row)
		hour.pending[key] = pending
	}
}

func (t *TokenUsageRecorder) appendRows(rows []TokenUsageRow) error {
	t.fileMu.Lock()
	defer t.fileMu.Unlock()
	_, err := fsutil.AppendLines(t.path, rows)
	return err
}

// readFileLocked sums the log into one count per key, dropping rows older
// than the cutoff. The caller holds fileMu.
func (t *TokenUsageRecorder) readFileLocked(cutoff int64) (map[tokenUsageKey]TokenUsageRow, error) {
	merged := map[tokenUsageKey]TokenUsageRow{}
	err := fsutil.ReadLines(t.path, func(row TokenUsageRow) {
		if key, ok := row.key(); ok && key.Hour >= cutoff {
			existing := merged[key]
			existing.add(row)
			merged[key] = existing
		}
	})
	return merged, err
}

// compact rewrites the log as one row per key within the retention window.
func (t *TokenUsageRecorder) compact() error {
	now := t.clock().UTC()
	cutoff := now.Add(-tokenUsageRetention).Truncate(time.Hour).Unix()
	t.fileMu.Lock()
	defer t.fileMu.Unlock()
	merged, err := t.readFileLocked(cutoff)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			t.lastCompactedHr = now.Truncate(time.Hour).Unix()
		}
		return err
	}
	if err := fsutil.WriteFileAtomic(t.path, fsutil.Lines(sortedTokenUsageRows(merged, 0)), 0o600); err != nil {
		return err
	}
	t.lastCompactedHr = now.Truncate(time.Hour).Unix()
	return nil
}

// RunFlushLoop flushes on a timer for the life of the process. Shutdown calls
// Flush directly so the last few minutes are written as well.
func (t *TokenUsageRecorder) RunFlushLoop(ctx context.Context) {
	if t == nil || t.path == "" {
		return
	}
	t.flushLoopStarted.Do(func() {
		go func() {
			ticker := time.NewTicker(tokenUsageFlushInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					_ = t.Flush()
					return
				case <-ticker.C:
					_ = t.Flush()
				}
			}
		}()
	})
}

// Rows returns every row whose hour starts at or after since, merging the
// log with what this process has not written yet.
func (t *TokenUsageRecorder) Rows(since time.Time) ([]TokenUsageRow, error) {
	if t == nil {
		return []TokenUsageRow{}, nil
	}
	cutoff := since.UTC().Truncate(time.Hour).Unix()
	merged := map[tokenUsageKey]TokenUsageRow{}
	if t.path != "" {
		t.fileMu.Lock()
		fromFile, err := t.readFileLocked(cutoff)
		t.fileMu.Unlock()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		merged = fromFile
	}
	t.mu.Lock()
	for hourStart, hour := range t.hours {
		if hourStart < cutoff {
			continue
		}
		source := hour.pending
		if t.path == "" {
			source = hour.total
		}
		for key, counts := range source {
			existing := merged[key]
			existing.add(counts)
			merged[key] = existing
		}
	}
	t.mu.Unlock()
	return sortedTokenUsageRows(merged, cutoff), nil
}

func sortedTokenUsageRows(merged map[tokenUsageKey]TokenUsageRow, cutoff int64) []TokenUsageRow {
	keys := make([]tokenUsageKey, 0, len(merged))
	for key := range merged {
		if key.Hour >= cutoff {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.Hour != b.Hour {
			return a.Hour < b.Hour
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		if a.AccountID != b.AccountID {
			return a.AccountID < b.AccountID
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.Client < b.Client
	})
	rows := make([]TokenUsageRow, 0, len(keys))
	for _, key := range keys {
		rows = append(rows, merged[key].of(key))
	}
	return rows
}

// NormalizeClientName validates a self-reported client name: 1-64 characters
// from [A-Za-z0-9._-]. Anything else is ignored rather than cleaned up, so a
// label on the dashboard is always exactly what a client sent.
func NormalizeClientName(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > tokenUsageMaxClientLength {
		return ""
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return ""
		}
	}
	return value
}

var tailnetPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fd7a:115c:a1e0::/48"),
}

func tailnetRemoteAddr(remoteAddr string) bool {
	host := clientRemoteIPFromAddr(remoteAddr)
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range tailnetPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func clientRemoteIPFromAddr(remoteAddr string) string {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return strings.Trim(remoteAddr, "[]")
}

// statedClient is the name that a request brings itself: its client's own
// (ClientNameHeader), else that of its access token. A turn passed on to a peer
// carries it (forwardToPeer), since the peer sees only this daemon's token.
func statedClient(r *http.Request) string {
	if r == nil {
		return ""
	}
	if name := NormalizeClientName(r.Header.Get(ClientNameHeader)); name != "" {
		return name
	}
	return NormalizeClientName(namedCaller(r))
}

// tokenUsageClient resolves who sent a request, in order: the X-Subrouter-Client
// header, a hash of the user email header, the name of the access token that let
// it in, the tailnet node name behind the connection, then "unknown". The returned function may block on a tailnet
// lookup, so callers run it off the response path.
func (t *TokenUsageRecorder) tokenUsageClient(r *http.Request, userEmail string) (resolve func() string, blocking bool) {
	if r != nil {
		if name := NormalizeClientName(r.Header.Get(ClientNameHeader)); name != "" {
			return func() string { return name }, false
		}
	}
	if hash := userEmailHash(userEmail); hash != "" {
		return func() string { return "user:" + hash }, false
	}
	if name := statedClient(r); name != "" {
		return func() string { return name }, false
	}
	if t == nil || t.whois == nil || r == nil || !tailnetRemoteAddr(r.RemoteAddr) {
		return func() string { return tokenUsageUnknownClient }, false
	}
	host := clientRemoteIPFromAddr(r.RemoteAddr)
	if name, found := t.cachedClient(host); found {
		return func() string { return name }, false
	}
	remoteAddr := r.RemoteAddr
	return func() string {
		// A long-lived connection may resolve more than once; the first
		// answer is cached for the rest.
		if name, found := t.cachedClient(host); found {
			return name
		}
		ctx, cancel := context.WithTimeout(context.Background(), tokenUsageWhoIsTimeout)
		defer cancel()
		name := tokenUsageUnknownClient
		if identity, ok := t.whois.Lookup(ctx, remoteAddr); ok {
			if node := tailnetNodeLabel(identity.NodeName); node != "" {
				name = node
			}
		}
		t.storeClient(host, name)
		return name
	}, true
}

// tailnetNodeLabel reduces a MagicDNS name to its first label, which is the
// machine name and matches what `sr` reports by default.
func tailnetNodeLabel(nodeName string) string {
	nodeName = strings.TrimSuffix(strings.TrimSpace(nodeName), ".")
	if index := strings.IndexByte(nodeName, '.'); index > 0 {
		nodeName = nodeName[:index]
	}
	return NormalizeClientName(nodeName)
}

func (t *TokenUsageRecorder) cachedClient(host string) (string, bool) {
	t.clientCacheMu.Lock()
	defer t.clientCacheMu.Unlock()
	entry, found := t.clientCache[host]
	if !found || t.clock().After(entry.expires) {
		return "", false
	}
	return entry.name, true
}

func (t *TokenUsageRecorder) storeClient(host, name string) {
	t.clientCacheMu.Lock()
	defer t.clientCacheMu.Unlock()
	if len(t.clientCache) >= tokenUsageClientCacheN {
		t.clientCache = map[string]tokenUsageClientEntry{}
	}
	t.clientCache[host] = tokenUsageClientEntry{name: name, expires: t.clock().Add(tokenUsageClientTTL)}
}

// recordWithClient records once the client is known, off the caller's
// goroutine when that needs a tailnet lookup.
func (t *TokenUsageRecorder) recordWithClient(provider, accountID, model string, resolve func() string, blocking bool, usage tokencount.Usage, ok bool, turn tokenUsageTurn) {
	if t == nil {
		return
	}
	if !blocking {
		t.recordTurn(provider, accountID, model, resolve(), usage, ok, turn)
		return
	}
	go t.recordTurn(provider, accountID, model, resolve(), usage, ok, turn)
}

// tokenUsageRequest is what the proxy knows about a model request before its
// response arrives.
type tokenUsageRequest struct {
	userEmail    string
	requestModel string
	// agent and session are the request's session, "" when its id is
	// one-shot (tokenUsageTrackedSession), and sessionKey is
	// tokenUsageSessionKey for it.
	agent, session, sessionKey string
	// sessionModel is the pool model the request's prompt cache belongs to.
	sessionModel string
	// placedAccountID is the account placement picked.
	placedAccountID string
	// agentID is the request's X-Claude-Code-Agent-Id, "" on a main thread.
	agentID string
	// started is when the request arrived.
	started time.Time
}

// wrapTokenUsageBody installs usage accounting on a final HTTP response.
// Successful model turns are counted in full; a model request that ends in
// an upstream error response counts only in upstream_errors.
func (s Server) wrapTokenUsageBody(response *http.Response, r *http.Request, request tokenUsageRequest, account accounts.Account) {
	if response == nil || r == nil || !tokenUsageCountedRequest(r.Method, r.URL.Path) || sentOn(response.StatusCode, response.Header) {
		return
	}
	served := response.StatusCode >= 200 && response.StatusCode < 300
	recorder := s.TokenUsage
	var resolve func() string
	var blocking bool
	if recorder != nil {
		resolve, blocking = recorder.tokenUsageClient(r, request.userEmail)
	}
	provider := account.Provider
	if provider == "" {
		provider = accounts.ProviderCodex
	}
	accountID := account.ID
	if accountID == "" {
		// A retry layer answered from outside the pool (the Azure or Fable
		// fallback) and tagged the response with no account.
		accountID = tokenUsageFallbackAccount
	}
	if !served {
		recorder.recordWithClient(string(provider), accountID, request.requestModel, resolve, blocking, tokencount.Usage{}, false,
			tokenUsageTurn{errorStatus: response.StatusCode})
		return
	}
	// A Claude API key is metered against its free credit grant whether or
	// not token accounting is enabled.
	meter := s.meterClaudeCredit(account)
	if response.Body == nil || recorder == nil && meter == nil && (s.Sessions == nil || request.session == "") {
		return
	}
	response.Body = newTokenUsageBody(response.Body, response.Header.Get("Content-Type"), func(answer tokencount.Answer, firstByte, finished time.Time) {
		model := answer.Model
		if model == "" {
			model = request.requestModel
		}
		if meter != nil && answer.Known {
			meter(model, answer.Usage)
		}
		s.noteSpent(request.agent, request.session, accountID, model, answer.Usage, finished)
		turn := tokenUsageTurn{
			sessionKey:      request.sessionKey,
			sessionModel:    request.sessionModel,
			placedAccountID: request.placedAccountID,
			agentID:         request.agentID,
			requestedModel:  clientModel(r),
			stopReason:      answer.Stop,
		}
		if !request.started.IsZero() {
			if !firstByte.IsZero() {
				turn.ttfb, turn.ttfbOK = firstByte.Sub(request.started), true
			}
			turn.duration, turn.durationOK = finished.Sub(request.started), true
		}
		recorder.recordWithClient(string(provider), accountID, model, resolve, blocking, answer.Usage, answer.Known, turn)
	})
}

// deviceUsagePath is upstream's name for token-usage?by=client.
const deviceUsagePath = "/_subrouter/device-usage"

// handleTokenUsage serves GET /_subrouter/token-usage?since=24h|RFC3339, one row for each hour, or
// with ?by=client one for each client on each account and model.
func (s Server) handleTokenUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	now := time.Now().UTC()
	if s.TokenUsage != nil {
		now = s.TokenUsage.clock().UTC()
	}
	since, err := parseTokenUsageSince(r.URL.Query().Get("since"), now)
	by := r.URL.Query().Get("by")
	if r.URL.Path == deviceUsagePath {
		by = "client"
	}
	if err == nil && by != "" && by != "client" {
		err = errors.New("by can only be client")
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rows, err := s.TokenUsage.Rows(since)
	if err != nil {
		http.Error(w, "read token usage: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if by != "" {
		summed := map[tokenUsageKey]TokenUsageRow{}
		for _, row := range rows {
			key, _ := row.key()
			key.Hour = 0
			sum := summed[key]
			sum.add(row)
			sum.FirstHour, sum.LastHour = cmp.Or(sum.FirstHour, row.Hour), row.Hour // the oldest comes first
			summed[key] = sum
		}
		rows = sortedTokenUsageRows(summed, 0)
	}
	writeJSON(w, struct {
		Since       string          `json:"since"`
		GeneratedAt string          `json:"generated_at"`
		Rows        []TokenUsageRow `json:"rows"`
	}{
		Since:       since.Format(time.RFC3339),
		GeneratedAt: now.Format(time.RFC3339),
		Rows:        rows,
	})
}

// parseTokenUsageSince accepts a Go duration ("24h", "90m") or an RFC3339
// time, defaults to 24h, and clamps to the 30-day retention window.
func parseTokenUsageSince(value string, now time.Time) (time.Time, error) {
	value = strings.TrimSpace(value)
	oldest := now.Add(-tokenUsageRetention)
	since := now.Add(-tokenUsageDefaultSince)
	if value != "" {
		if duration, err := time.ParseDuration(value); err == nil {
			if duration < 0 {
				return time.Time{}, errors.New("since must be a positive duration or an RFC3339 time")
			}
			since = now.Add(-duration)
		} else if parsed, err := time.Parse(time.RFC3339, value); err == nil {
			since = parsed.UTC()
		} else {
			return time.Time{}, errors.New("since must be a duration like 24h or an RFC3339 time")
		}
	}
	if since.Before(oldest) {
		since = oldest
	}
	return since.UTC().Truncate(time.Hour), nil
}

// recordWebSocketTokenUsage counts a Codex WebSocket turn by the event that ends it.
// A turn is one response.create, so a connection that runs many turns counts each of them.
func (s Server) recordWebSocketTokenUsage(provider accounts.Provider, accountID, agent, sessionID string, modelState *webSocketModelState, poolModel string, body []byte) {
	if modelState == nil || !tokencount.MayEnd(body) {
		return
	}
	var reader tokencount.Reader
	reader.Event(body)
	answer := reader.Answer()
	if !answer.Ended {
		return
	}
	if answer.Known {
		modelState.noteInputTokens(answer.InputTokens) // for the failover's size cap
	}
	model := answer.Model
	if model == "" {
		model = webSocketTurnModel(modelState, poolModel)
	}
	s.noteSpent(agent, sessionID, accountID, model, answer.Usage, time.Now())
	if s.TokenUsage == nil || modelState.usageClient == nil {
		return
	}
	turn := tokenUsageTurn{sessionKey: tokenUsageSessionKey(provider, agent, sessionID), sessionModel: webSocketTurnModel(modelState, poolModel), placedAccountID: accountID, stopReason: answer.Stop}
	turn.ttfb, turn.ttfbOK, turn.duration, turn.durationOK = modelState.turnTiming(time.Now())
	resolve, blocking := modelState.usageClient, modelState.usageClientBlocking
	s.TokenUsage.recordWithClient(string(provider), accountID, model, resolve, blocking, answer.Usage, answer.Known, turn)
}
