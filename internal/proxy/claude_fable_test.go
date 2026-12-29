package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	sqtypes "github.com/aws/aws-sdk-go-v2/service/servicequotas/types"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
)

func fableStreamTestServer(rt bedrockRoundTripFunc) Server {
	return Server{Bedrock: &BedrockConfig{
		Regions:   []string{"us-east-1", "us-west-2"},
		Sources:   []BedrockCredentialSource{{Name: "aw0", Credentials: staticBedrockCreds()}},
		Transport: rt,
	}}
}

var fableStreamTestBody = []byte(`{"model":"claude-fable-5","stream":true,"max_tokens":8,"messages":[]}`)

// handles is what a client gets from a server in a synctest bubble. The front that each server of a test has ends after two
// minutes, and no bubble ends before.
func handles(server Server, r *http.Request) *httptest.ResponseRecorder {
	client := httptest.NewRecorder()
	server.Handler().ServeHTTP(client, r)
	time.Sleep(3 * time.Minute)
	return client
}

func paidAnswer(status int, kind string, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(bytes.NewReader(body))}
}

// Who is asked for a Fable turn, in which order: the subscriptions, then Bedrock, then the key that is paid by use, which
// takes the turn whatever Bedrock fails with. A key of the pool never comes before Bedrock: it costs money too. With
// Bedrock first, what it refuses comes to the subscriptions as the client sent it. The key's request carries no login of
// a subscription, and no field that Anthropic takes from subscriptions alone.
//
// Nothing else goes these ways: no turn of Opus, also where it stands in for Fable, no chat that is pinned to its account,
// no count of tokens, for which Bedrock would write an answer, and nothing more once the client has left.
func TestThePaidRoutesOfFableInTheirOrder(t *testing.T) {
	const served = `{"type":"message"}`
	const streamFails = 1
	burst := func() *http.Response { return transientThrottleResponse("allowed", "") }
	for _, row := range []struct {
		name    string
		asks    string                // for something else than a turn of Fable
		first   bool                  // Bedrock comes before the subscriptions
		left    float64               // what the subscriptions have of Fable, as far as one knows
		pool    func() *http.Response // what they answer; nil: they serve
		bedrock int                   // what Bedrock answers. 0: no connection, streamFails: 200, and then an error
		key     string
		status  int
		asked   string
	}{
		{"nobody has Fable left", "", false, 0, nil, 200, "paid", 200, "bedrock"},
		{"Bedrock is throttled", "", false, 0, nil, 429, "paid", 200, "bedrock paid"},
		{"Bedrock does not like the turn", "", false, 0, nil, 400, "paid", 200, "bedrock paid"},
		{"Bedrock cannot be reached", "", false, 0, nil, 0, "paid", 200, "bedrock paid"},
		{"there is no key", "", false, 0, nil, 429, "", 429, "bedrock"},
		{"every subscription refuses", "", false, 1, opusRejected429, 200, "paid", 200, "tok-one tok-two bedrock"},
		{"a burst, which passes", "", false, 1, burst, 200, "paid", 429, "tok-one tok-one tok-one tok-two"},
		{"Bedrock is first", "", true, 1, nil, 200, "paid", 200, "bedrock"},
		{"Bedrock is first and throttled", "", true, 1, nil, 429, "paid", 200, "bedrock tok-one"},
		{"Bedrock is first, and its stream fails", "", true, 1, nil, streamFails, "paid", 200, "bedrock tok-one"},
		{"Bedrock is first, for Fable alone", "opus", true, 1, nil, 200, "paid", 200, "tok-one"},
		{"Bedrock is first, and the chat is pinned", "pinned", true, 1, nil, 200, "paid", 200, "tok-one"},
		{"Bedrock is first, and tokens are counted", "count", true, 1, nil, 200, "paid", 200, "tok-one"},
		{"the client leaves while Bedrock thinks", "leaves", false, 0, nil, 0, "paid", 502, "bedrock"},
		{"a subagent goes on as Opus, which is refused", "subagent", false, 0, opusRejected429, 200, "paid", 200, "tok-one tok-two of-the-pool"},
		{"a chat goes on as Opus, which is refused", "", false, 0, opusRejected429, 0, "", 200, "bedrock tok-one tok-two of-the-pool"},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, store, _ := opusPoolServer(t, row.left, 1)
				if _, err := store.Put("claude", "s", "one@example.com", ""); err != nil {
					t.Fatal(err)
				}
				there, leave := context.WithCancel(t.Context())
				defer leave()
				body := `{"model":"claude-fable-5", "context_management":{"edits":[]},"max_tokens":8,"messages":[]}`
				if row.asks == "opus" {
					body = strings.Replace(body, "claude-fable-5", models.Opus, 1)
				}
				if row.bedrock == streamFails {
					body = strings.Replace(body, `"messages"`, `"stream":true,"messages"`, 1)
				}
				request := opusHandlerRequest(t, "s", body).WithContext(there)
				request.Header.Set("Authorization", "Bearer of-the-client")
				for _, name := range []string{"X-Forwarded-For", "Forwarded", "X-Real-Ip"} { // it came by a tunnel
					request.Header.Set(name, "192.0.2.7")
				}
				saysInternal(request.Header, map[bool]string{false: models.Fable, true: models.Opus}[row.asks == "opus"])
				switch row.asks {
				case "pinned":
					request.Header.Set("X-Subrouter-Account-ID", "one@example.com")
				case "count":
					request.URL.Path += "/count_tokens"
				case "subagent":
					request.Header.Set("X-Claude-Code-Agent-Id", "a1")
				}
				server.Accounts = append(server.Accounts, accounts.Account{ID: "key", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "of-the-pool"})
				server.FableBedrockPrimary, server.ClaudeFableAPIKey, server.LocalProxyToken = row.first, row.key, "of-the-client"
				var asked []string
				server.Bedrock = fableStreamTestServer(func(r *http.Request) (*http.Response, error) {
					asked = append(asked, "bedrock")
					if told := internalHeaders(r.Header); len(told) > 0 {
						t.Errorf("Bedrock is told %v", told)
					}
					if row.asks == "leaves" {
						if leave(); r.Context().Err() == nil {
							t.Error("Bedrock goes on for a client that has left")
						}
					}
					if row.bedrock == 0 {
						return nil, errors.New("connection reset by peer")
					}
					if row.bedrock == streamFails {
						return paidAnswer(200, "application/vnd.amazon.eventstream", buildBedrockExceptionFrame(t, "modelStreamErrorException", `{"message":"boom"}`)), nil
					}
					return paidAnswer(row.bedrock, "application/json", []byte(served)), nil
				}).Bedrock
				server.Bedrock.Regions = server.Bedrock.Regions[:1]
				server.Transport = bedrockRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Context().Err() != nil {
						return nil, r.Context().Err() // as a real one: nobody is asked
					}
					key, login := r.Header.Get("X-Api-Key"), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					asked = append(asked, key+login)
					sent, _ := io.ReadAll(r.Body)
					if told := internalHeaders(r.Header); len(told) > 0 || r.Header.Get("X-Claude-Code-Session-Id") != "said" {
						t.Errorf("%s is told %v in %v", key+login, told, r.Header)
					}
					if key == "paid" && strings.Contains(string(sent), "context_management") || key == "" && string(sent) != body && !strings.Contains(string(sent), standIn) || key != "" && login != "" || r.URL.Path != request.URL.Path {
						t.Errorf("%s is sent %s at %s, with %v", key+login, sent, r.URL, r.Header)
					}
					if key == "" && row.pool != nil {
						return row.pool(), nil
					}
					return paidAnswer(200, "application/json", []byte(served)), nil
				})
				client := handles(server, request)
				if got := strings.Join(asked, " "); client.Code != row.status || got != row.asked || row.status == 200 && client.Body.String() != served {
					t.Errorf("%d from %q, want %d from %q: %s", client.Code, got, row.status, row.asked, client.Body)
				}
			})
		})
	}
}

// Bedrock serves the Fable that the client asked for, in one piece or as a stream, also to a client that speaks Bedrock's
// own way, and the cost log names that model at its prices: what is kept for an hour costs more than for five minutes.
func TestBedrockServesTheFableThatWasAskedForAtItsPrice(t *testing.T) {
	const usage = `{"input_tokens":1000000,"cache_creation_input_tokens":1000000,"cache_creation":{"ephemeral_5m_input_tokens":400000,"ephemeral_1h_input_tokens":600000}`
	start, end := `{"type":"message_start","message":{"usage":`+usage+`}}}`, `{"type":"message_delta","usage":{"output_tokens":1000000}}`
	newest, _ := models.Bedrock(models.Fable)
	for _, row := range []struct {
		path, asked, served string
		stream              bool
	}{
		{"/v1/messages", "claude-fable-5-2[1m]", "us.anthropic.claude-fable-5-2", false},
		{"/v1/messages", "claude-fable-5-1", "us.anthropic.claude-fable-5-1", false},
		{"/v1/messages", "fable", newest, false},
		{"/v1/messages", "claude-fable-5-2[1m]", "us.anthropic.claude-fable-5-2", true},
		{"/bedrock/model/us.anthropic.claude-fable-5-1/invoke-with-response-stream", "", "us.anthropic.claude-fable-5-1", true},
	} {
		synctest.Test(t, func(t *testing.T) {
			var asked string
			server, _, _ := opusPoolServer(t, 0, 0)
			server.Bedrock = fableStreamTestServer(func(r *http.Request) (*http.Response, error) {
				if asked = r.URL.Path; row.stream {
					answer := paidAnswer(200, "application/vnd.amazon.eventstream", append(buildEventStreamFrame(t, start), buildEventStreamFrame(t, end)...))
					answer.Body = io.NopCloser(iotest.OneByteReader(answer.Body)) // a frame may come in pieces
					return answer, nil
				}
				return paidAnswer(200, "application/json", []byte(`{"type":"message","usage":`+usage+`,"output_tokens":1000000}}`)), nil
			}).Bedrock
			server.Bedrock.CostLogPath = filepath.Join(t.TempDir(), "bedrock-cost.jsonl")
			request := opusHandlerRequest(t, "s", fmt.Sprintf(`{"model":%q,"stream":%v,"max_tokens":8,"messages":[]}`, row.asked, row.stream))
			request.URL.Path = row.path
			client := handles(server, request)
			way := map[bool]string{false: "/invoke", true: "/invoke-with-response-stream"}[row.stream]
			if want := "/model/" + row.served + way; client.Code != 200 || asked != want {
				t.Errorf("%s of %q: %d, Bedrock was asked at %q, want %q", row.path, row.asked, client.Code, asked, want)
			}
			var record bedrockCostRecord
			line, _ := os.ReadFile(server.Bedrock.CostLogPath)
			_ = json.Unmarshal(bytes.TrimSpace(line), &record)
			p, _, _ := models.PriceOn(record.Model, time.Now().UTC().Format(time.DateOnly))
			want := p.New + p.Output + 0.4*p.ShortWrite + 0.6*p.LongWrite
			if record.Model != row.served || want == 0 || math.Abs(record.CostUSD-want) > 1e-6 {
				t.Errorf("%s of %q: the cost log says %s, want %s at $%v", row.path, row.asked, line, row.served, want)
			}
			// sr spend reads the page. An older turn counts for the month and not for the week.
			appendBedrockCostRecord(server.Bedrock.CostLogPath, bedrockCostRecord{Timestamp: time.Now().AddDate(0, 0, -9).Format(time.RFC3339), Model: "of long ago", CostUSD: 1})
			page := httptest.NewRecorder()
			server.handleBedrockCost(page, loopbackAdminRequest(http.MethodGet, "/_subrouter/bedrock-cost", nil))
			var spent BedrockCostSummary
			_ = json.Unmarshal(page.Body.Bytes(), &spent)
			if spent.Requests != 2 || math.Abs(spent.Week7dUSD-want) > 1e-6 || math.Abs(spent.Month30dUSD-want-1) > 1e-6 || spent.TotalUSD != spent.Month30dUSD ||
				spent.InputTokens != 1_000_000 || spent.OutputTokens != 1_000_000 || spent.CacheWriteTokens != 1_000_000 || spent.ByModel[strings.TrimPrefix(row.served, "us.anthropic.")].Requests != 1 {
				t.Errorf("the page says %s", page.Body)
			}
		})
	}
}

// Bedrock refuses fields and tools that Claude Code sends to Anthropic (a 400, "context_management: Extra inputs are not
// permitted", seen live), and each such turn went past it to the paid key. Its cache is asked for an hour, unless the
// client named a time; what only looks like that field in the text of a chat stays as it is. That cache is one region's, so each
// turn begins at the first one.
func TestWhatBedrockIsAskedForAFableTurn(t *testing.T) {
	const search = `{"type":"web_search_20250305","name":"web_search","max_uses":8}`
	const bash, edit = `{"name":"Bash","input_schema":{"type":"object"}}`, `{"type":"text_editor_20250124","name":"str_replace_editor"}`
	const quoted, short = `"text":"\"cache_control\":{\"type\":\"ephemeral\"}"`, `"cache_control":{"type":"ephemeral","ttl":"5m"}`
	var asked []byte
	s := fableStreamTestServer(func(r *http.Request) (*http.Response, error) {
		asked, _ = io.ReadAll(r.Body)
		if !strings.Contains(r.Host, "us-east-1") {
			t.Errorf("a turn begins at %s", r.Host)
		}
		return paidAnswer(200, "application/json", []byte(`{"type":"message"}`)), nil
	})
	for _, row := range []struct {
		fields     string
		has, lacks []string
	}{
		{`"context_management":{"edits":[]}`, []string{"anthropic_version"}, []string{"context_management", "tools"}},
		{`"tools":[` + search + `,` + bash + `,` + edit + `]`, []string{`"Bash"`, "text_editor_20250124"}, []string{"web_search"}},
		{`"tools":[` + search + `]`, nil, []string{"tools"}},
		{`"system":[{"type":"text",` + quoted + `,"cache_control":{"type":"ephemeral"}},{"type":"text","text":"s",` + short + `}]`, []string{`"ttl":"1h"`, quoted, short}, nil},
	} {
		resp, err := s.claudeFableBedrockResponse(t.Context(), []byte(`{"model":"claude-fable-5","max_tokens":8,"messages":[],`+row.fields+`}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		lacks := func(field string) bool { return !bytes.Contains(asked, []byte(field)) }
		if slices.ContainsFunc(row.has, lacks) || slices.ContainsFunc(row.lacks, func(field string) bool { return !lacks(field) }) {
			t.Errorf("%s: Bedrock is asked %s, which should have %q and not %q", row.fields, asked, row.has, row.lacks)
		}
	}
}

// A Bedrock stream that breaks off before the client has read anything that it shows is sent again, unseen. Thinking and a
// tool's input are kept back for a moment for that, and so is whatever a later model sends that nobody knows. After the
// first text, or once that moment is over, the client gets the error, since a second try would double what it has shown.
// A stream that says nothing is given up, sooner once it has begun, but not the last try: a long prompt is silent for minutes,
// and until 2026-08-26 such a turn was never served. Each try goes to the next region. A stream that has begun and then stands still, breaks off or
// is throttled ends with an error that Claude Code tries again after, and never looks whole.
func TestABedrockStreamThatShedsBeforeContentIsSentAgain(t *testing.T) {
	const (
		start   = `{"type":"message_start","message":{"usage":{"input_tokens":4}}}`
		thinks  = `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`
		thought = `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`
		unknown = `{"type":"content_block_delta","index":0,"delta":{"type":"redacted_thinking_delta"}}`
		writes  = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
		text    = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`
		calls   = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_y","name":"Bash","input":{}}}`
		primes  = `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}`
		input   = `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"ls\"}"}}`
		closes  = `{"type":"content_block_stop","index":0}`
		ends    = `{"type":"message_delta","usage":{"output_tokens":9}}`
		stop    = `{"type":"message_stop"}`
		shed    = `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
		wrong   = `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`
		ping    = `{"type":"ping"}`
		second  = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"second"}}`
		long    = 10 * time.Minute
	)
	type stream []any // events, and pauses between them
	good := stream{start, writes, second, stop}
	slow := claudeFableBedrockStreamIdleTimeout - time.Second
	kept := claudeFableBedrockCommitWindow + time.Second // for longer than thinking is kept back, and a tool's input is kept longer
	var pings, flood stream
	for range 60 {
		pings = append(pings, ping, long/60)
	}
	toolLong := stream{start, calls, input}
	for waited := time.Duration(0); waited <= claudeFableBedrockToolJSONCommitWindow; waited += kept {
		toolLong = append(toolLong, kept, input)
	}
	toolLong = append(toolLong, shed)
	for range 9 {
		flood = append(flood, `{"type":"ping","x":"`+strings.Repeat("x", 1<<20)+`"}`)
	}
	for _, row := range []struct {
		name   string
		first  stream
		always bool // Bedrock never gets better
		tries  int
		status int
		has    []string
	}{
		{"late: the thinking that came is out", stream{start, thinks, thought, kept, thought, shed}, false, 1, 200, []string{"hmm", "overloaded_error"}},
		{"late: so is a piece that nobody knows", stream{start, thinks, unknown, kept, unknown, shed}, false, 1, 200, []string{"redacted_thinking_delta", "overloaded_error"}},
		{"late: so is a tool's input after a longer time", toolLong, false, 1, 200, []string{"toolu_y", "overloaded_error"}},
		{"late, but nothing was thought yet", stream{start, thinks, kept, shed}, false, 2, 200, []string{"second"}},
		{"at once", stream{shed}, false, 2, 200, []string{"second"}},
		{"at once, each time", stream{shed}, true, claudeFableBedrockStreamAttempts, 503, []string{"overloaded_error"}},
		{"a throttle of AWS", stream{buildBedrockExceptionFrame(t, "throttlingException", `{"message":"Too many requests"}`)}, false, 2, 200, []string{"second"}},
		{"after the start", stream{start, shed}, false, 2, 200, []string{"second"}},
		{"in early thinking", stream{start, thinks, thought, thought, shed}, false, 2, 200, []string{"second"}},
		{"in something that nobody knows", stream{start, thinks, unknown, shed}, false, 2, 200, []string{"second"}},
		{"after an empty first piece", stream{start, calls, primes, shed}, false, 2, 200, []string{"second"}},
		{"in a tool's input", stream{start, calls, input, kept, input, shed}, false, 2, 200, []string{"second"}},
		{"after text", stream{start, writes, text, shed}, false, 1, 200, []string{"hi", "overloaded_error"}},
		{"the request is wrong", stream{wrong}, false, 1, 503, []string{"invalid_request_error"}},
		{"not at all: a tool is called", stream{start, calls, input, closes, ends, stop}, false, 1, 200, []string{"toolu_y", `{\"command\":\"ls\"}`, "event: message_stop"}},
		{"it stands still after the start", stream{start, long}, false, 2, 200, []string{"second"}},
		{"each try is silent for ten minutes, and then all is well", append(stream{long}, good...), true, claudeFableBedrockStreamAttempts, 200, []string{"second"}},
		{"it says for ten minutes only that it lives", append(pings, good...), false, 1, 200, []string{"second"}},
		{"it says that it lives with nine megabytes, and nothing more", append(flood, long), false, 1, 200, []string{"overloaded_error"}},
		{"it stands still after text", stream{start, writes, text, long}, false, 1, 200, []string{"hi", "overloaded_error"}},
		{"it breaks off after text", stream{start, writes, text}, false, 1, 200, []string{"hi", "api_error"}},
		{"AWS throttles it after text", stream{start, writes, text, buildBedrockExceptionFrame(t, "throttlingException", `{"message":"Rate exceeded"}`)}, false, 1, 200, []string{"hi", "overloaded_error"}},
		{"it pauses between two words", stream{start, writes, text, slow, text, slow, second, stop}, false, 1, 200, []string{
			"event: content_block_delta\ndata: " + second + "\n\nevent: message_stop\ndata: " + stop + "\n\n"}},
		{"a long prompt takes two minutes", append(stream{2 * time.Minute}, good...), false, 1, 200, []string{"second"}},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer time.Sleep(4 * long) // until Bedrock has said all, to nobody
				tries, began := 0, time.Now()
				s := fableStreamTestServer(func(r *http.Request) (*http.Response, error) {
					events := good
					if tries++; tries == 1 || row.always {
						events = row.first
					}
					if region := []string{"us-west-2", "us-east-1"}[tries%2]; !strings.Contains(r.Host, region) {
						t.Errorf("try %d goes to %s, want %s", tries, r.Host, region)
					}
					out, in := io.Pipe()
					go func() {
						defer in.Close()
						for _, event := range events {
							switch event := event.(type) {
							case time.Duration:
								time.Sleep(event)
							case []byte:
								_, _ = in.Write(event)
							case string:
								_, _ = in.Write(buildEventStreamFrame(t, event))
							}
						}
					}()
					return &http.Response{StatusCode: http.StatusOK, Body: out, Header: http.Header{"Content-Type": {"application/vnd.amazon.eventstream"}}}, nil
				})
				resp, err := s.claudeFableBedrockResponse(t.Context(), fableStreamTestBody)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				took := time.Since(began)
				if row.tries == 1 && took >= long/2 || len(row.first) == 2 && row.first[0] == start && took > claudeFableBedrockPeekIdleTimeout+10*time.Second {
					t.Errorf("the client had no word for %s", took)
				}
				got, err := io.ReadAll(resp.Body)
				if row.status == 200 && strings.Contains(string(got), "event: message_stop") == strings.Contains(string(got), "event: error") {
					t.Errorf("it looks whole and broken, or neither: %s", got)
				}
				if err != nil || resp.StatusCode != row.status || tries != row.tries {
					t.Errorf("%d after %d tries (%v), want %d after %d", resp.StatusCode, tries, err, row.status, row.tries)
				}
				for _, want := range row.has {
					if !strings.Contains(string(got), want) {
						t.Errorf("the client's answer lacks %s: %s", want, got)
					}
				}
				if row.tries == 2 && (strings.Contains(string(got), "overloaded_error") || strings.Contains(string(got), "hmm") || strings.Contains(string(got), "toolu_y")) {
					t.Errorf("the client sees the first try: %s", got)
				}
			})
		})
	}
}

// awsQuotas is AWS, where a quota is looked up and more of it is asked for.
type awsQuotas struct {
	now   float64
	asked func(code string, desired float64)
}

func (q awsQuotas) GetServiceQuota(context.Context, *servicequotas.GetServiceQuotaInput, ...func(*servicequotas.Options)) (*servicequotas.GetServiceQuotaOutput, error) {
	return &servicequotas.GetServiceQuotaOutput{Quota: &sqtypes.ServiceQuota{Value: &q.now}}, nil
}

func (q awsQuotas) RequestServiceQuotaIncrease(_ context.Context, in *servicequotas.RequestServiceQuotaIncreaseInput, _ ...func(*servicequotas.Options)) (*servicequotas.RequestServiceQuotaIncreaseOutput, error) {
	q.asked(*in.QuotaCode, *in.DesiredValue)
	return &servicequotas.RequestServiceQuotaIncreaseOutput{}, nil
}

// With --bedrock-autobump a throttled turn asks AWS for twice the quota, in the region that throttled, up to a cap, and
// once for as long as AWS may think about it. Each version of a model has a quota of its own: until 2026-12-29 a
// throttled Fable 5.2 raised that of Fable 5, and stayed throttled.
func TestAThrottledModelRaisesItsOwnQuotaOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bumper, asked := NewBedrockQuotaBumper(aws.Config{}, nil), []string(nil)
		for region, quota := range map[string]float64{"us-east-1": 200_000, "us-west-2": bumper.maxValue - 1} {
			bumper.clients[region] = awsQuotas{quota, func(code string, desired float64) {
				asked = append(asked, fmt.Sprint(region, " ", code, " ", int(desired)))
			}}
		}
		throttled := func(region, model string, want ...string) {
			t.Helper()
			s := fableStreamTestServer(func(*http.Request) (*http.Response, error) {
				return paidAnswer(429, "application/json", []byte(`{"message":"Too many tokens, please wait before trying again."}`)), nil
			})
			s.Bedrock.Regions, s.Bedrock.Sources[0].Bumper, asked = []string{region}, bumper, nil
			resp, ok := s.claudeFableFallbackResponse(httptest.NewRequest("POST", "/v1/messages", nil), []byte(`{"model":"`+model+`","messages":[]}`), "")
			if !ok || resp.StatusCode != 429 {
				t.Fatalf("%v %v, want Bedrock's 429", resp, ok)
			}
			if synctest.Wait(); !slices.Equal(asked, want) {
				t.Errorf("%s in %s: AWS is asked for %q, want %q", model, region, asked, want)
			}
		}
		older, newer := models.BedrockQuota("us.anthropic.claude-fable-5"), models.BedrockQuota("us.anthropic.claude-fable-5-2")
		if older == newer || newer == "" {
			t.Fatalf("calibration: the quotas are %q and %q", older, newer)
		}
		throttled("us-east-1", "claude-fable-5-2[1m]", "us-east-1 "+newer+" 400000")
		throttled("us-east-1", "claude-fable-5-2[1m]")
		throttled("us-east-1", "claude-fable-5", "us-east-1 "+older+" 400000")
		throttled("us-west-2", "claude-fable-5-2", fmt.Sprint("us-west-2 ", newer, " ", int(bumper.maxValue)))
		throttled("us-east-1", "us.anthropic.claude-nobody-knows-1") // which has no quota in the table
		time.Sleep(bumper.cooldown + time.Second)
		throttled("us-east-1", "claude-fable-5-2", "us-east-1 "+newer+" 400000")
	})
}
