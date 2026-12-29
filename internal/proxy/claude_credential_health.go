package proxy

import (
	"bytes"
	"cmp"
	"compress/flate"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zlib"
	"github.com/klauspost/compress/zstd"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/internal/models"
)

const (
	// claudeLivenessProbeInterval bounds liveness probes of accounts the
	// usage sweep otherwise skips (exhausted until a known reset).
	claudeLivenessProbeInterval = 15 * time.Minute
	claudeErrorBodyMax          = 64 << 10
)

// barredProbeInterval is how long an organization that lets its logins in no more is left alone between two small questions: a
// quarter of an hour, and an hour once that has lasted for half a day. It may stay so for good.
func barredProbeInterval(refusal loginRefusal, now time.Time) time.Duration {
	if now.Sub(refusal.FirstSeen) > 12*time.Hour {
		return time.Hour
	}
	return claudeLivenessProbeInterval
}

func writeFileAtomic(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, data, 0o600)
}

// noteClaudeCredentialResponse takes in a Claude 401 or 403 whose words
// (decodedBody, as peekResponseBodyPrefix has it) are final for the login, and returns
// which kind of refusal it is, "" for none.
func (s Server) noteClaudeCredentialResponse(account accounts.Account, status int, header http.Header, decodedBody []byte) string {
	if (status != http.StatusUnauthorized && status != http.StatusForbidden) || account.ID == "" ||
		accountProviderOrCodex(account) != accounts.ProviderClaude || s.claudeAuthMode(account) == accounts.AuthModeAPIKey {
		return ""
	}
	envelope := agentclaude.ParseErrorEnvelope(decodedBody)
	kind := agentclaude.ClassifyCredentialDeath(status, envelope.Type, envelope.Message)
	if kind != "" {
		s.refuseLogin(account, loginRefusal{Kind: loginKind(kind), Status: status, ErrorType: envelope.Type, ErrorMessage: envelope.Message,
			RequestID: cmp.Or(envelope.RequestID, agentclaude.BoundedToken(header.Get("request-id"))), Source: "proxy"})
	}
	return kind
}

// askClaudeLimits asks a model of each family, with one token, for the limit
// that only its own answers name, and records what the answer proves: a
// credential death, or a live credential. An answer without limits is an error
// or nothing, never a used-up meter: a bare 429 is a burst, or a question that
// does not look like Claude Code.
//
// A setup token cannot read the usage endpoint. When it can't have the model
// either, the answer says nothing about the rest of the plan, and the account
// got no turns at all. A model that every plan has then names its limits, and the
// family's own counts as spent.
func (r *AccountRef) askClaudeLimits(ctx context.Context, client *http.Client, account accounts.Account, families []models.Family) (windows []accounts.UsageWindow, err error) {
	if r.PinOnlyAccount(account.ID) {
		// A Messages call spends the quota of an account that only its pinned
		// sessions spend (§98). No windows and no error: the usage read stands
		// alone, as when the question has nothing to add.
		return nil, nil
	}
	ask := func(family string) (agentclaude.Answer, error) {
		asked := time.Now()
		answer, err := agentclaude.Ask(ctx, client, account.Token, family)
		if err == nil {
			r.noteClaudeProbeResult(account, answer, asked)
		}
		return answer, err
	}
	for _, family := range families {
		answer, err := ask(family.Name)
		if err != nil {
			return nil, err
		}
		if answer.Refused && !hasAccountWindows(answer.Windows) && r.claudeUsageScopeDeniedFor(ctx, account) {
			if !hasAccountWindows(windows) {
				if answer, err = ask(models.ForLimits); err != nil {
					return nil, err
				}
			}
			if hasAccountWindows(windows) || hasAccountWindows(answer.Windows) {
				answer.Windows = append(answer.Windows, accounts.UsageWindow{Name: family.Window, Feature: family.Name, UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60})
			}
		}
		if len(answer.Windows) == 0 && answer.Failure != nil {
			return nil, answer.Failure
		}
		windows = mergeUsageWindows(windows, answer.Windows)
	}
	return windows, nil
}

func (r *AccountRef) noteClaudeProbeResult(account accounts.Account, result agentclaude.Answer, asked time.Time) {
	if r == nil || account.ID == "" || account.AuthMode == accounts.AuthModeAPIKey {
		return
	}
	if result.Alive() {
		r.logins().works(account, asked, byTurn)
	} else if result.Failure != nil {
		r.hearLogin(account, result.Failure, asked)
	}
}

// probeClaudeLiveness checks a Claude account that the usage sweep skips
// (exhausted until a known reset) so its credential death is noticed
// without traffic. Its answer is liveness evidence only, never a score.
func (r *AccountRef) probeClaudeLiveness(ctx context.Context, client *http.Client, account accounts.Account) {
	if r.PinOnlyAccount(account.ID) {
		// Never a paid probe on a pin-only account (§98).
		return
	}
	asked := time.Now()
	result, err := agentclaude.Ask(ctx, client, account.Token, models.ForLogin)
	if err != nil {
		return
	}
	r.noteClaudeProbeResult(account, result, asked)
}

// decodedUpstreamBody undoes the response Content-Encoding of an error body
// prefix so classifiers and logs see the JSON envelope. The Go transport
// already decodes gzip it asked for itself; this covers an upstream that
// answered an encoding the client offered. It returns body unchanged when
// the encoding is unknown or the bytes do not decode.
func decodedUpstreamBody(body []byte, header http.Header) []byte {
	encoding := strings.ToLower(strings.TrimSpace(header.Get("Content-Encoding")))
	if len(body) == 0 || encoding == "" || encoding == "identity" {
		return body
	}
	var reader io.Reader
	switch encoding {
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return body
		}
		defer gz.Close()
		reader = gz
	case "deflate":
		// HTTP deflate is zlib-wrapped; some servers send raw deflate.
		if zr, err := zlib.NewReader(bytes.NewReader(body)); err == nil {
			defer zr.Close()
			reader = zr
		} else {
			fr := flate.NewReader(bytes.NewReader(body))
			defer fr.Close()
			reader = fr
		}
	case "br":
		reader = brotli.NewReader(bytes.NewReader(body))
	case "zstd":
		decoder, err := zstd.NewReader(bytes.NewReader(body), zstd.WithDecoderMaxMemory(claudeErrorBodyMax*4))
		if err != nil {
			return body
		}
		defer decoder.Close()
		reader = decoder
	default:
		return body
	}
	decoded, err := io.ReadAll(io.LimitReader(reader, claudeErrorBodyMax))
	if len(decoded) == 0 || (err != nil && !json.Valid(decoded)) {
		// A failed decode (for example raw-deflate garbage from a body that
		// was never compressed) keeps the original bytes.
		return body
	}
	return decoded
}
