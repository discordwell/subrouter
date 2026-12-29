package proxy

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/tokencount"
)

type bedrockRoundTripFunc func(*http.Request) (*http.Response, error)

func (f bedrockRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func staticBedrockCreds() aws.CredentialsProvider { return namedBedrockCreds("AKIAEXAMPLE") }

func namedBedrockCreds(accessKey string) aws.CredentialsProvider {
	return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: "secret", Source: accessKey}, nil
	})
}

// buildFrame is a frame of AWS: two lengths, a checksum that nobody reads, the headers, the payload and a checksum again.
func buildFrame(headers, payload []byte) []byte {
	frame := binary.BigEndian.AppendUint32(nil, uint32(16+len(headers)+len(payload)))
	frame = binary.BigEndian.AppendUint32(frame, uint32(len(headers)))
	return append(append(append(append(frame, 0, 0, 0, 0), headers...), payload...), 0, 0, 0, 0)
}

// buildEventStreamFrame is an event of Anthropic's as Bedrock streams it.
func buildEventStreamFrame(t *testing.T, eventJSON string) []byte {
	t.Helper()
	return buildFrame(nil, []byte(`{"bytes":"`+base64.StdEncoding.EncodeToString([]byte(eventJSON))+`"}`))
}

// buildBedrockExceptionFrame is an error of AWS in the middle of a stream.
func buildBedrockExceptionFrame(t *testing.T, exceptionType, body string) []byte {
	t.Helper()
	var headers []byte
	for _, h := range [][2]string{{":message-type", "exception"}, {":exception-type", exceptionType}, {":event-type", exceptionType}} {
		headers = append(append(append(headers, byte(len(h[0]))), h[0]...), 7)
		headers = append(binary.BigEndian.AppendUint16(headers, uint16(len(h[1]))), h[1]...)
	}
	return buildFrame(headers, []byte(body))
}

// Claude Code asks the daemon as it would ask Bedrock, and the daemon signs that with an AWS login of its own: for the region
// that it goes to, and without the token that the client came with. Turns begin with each login of each region in turn. One that
// is throttled, or that a region cannot serve, goes on to the next, and one that is wrong in itself does not. With a gateway
// token nobody spends on this without it.
func TestTheBedrockGatewaySignsAndGoesRoundRobin(t *testing.T) {
	const turn = `{"anthropic_version":"bedrock-2023-05-31"}`
	var asked []string
	var answers []int // one after the other, and then all is well
	signed := regexp.MustCompile(`^AWS4-HMAC-SHA256 Credential=(\w+)/\d+/([\w-]+)/bedrock/aws4_request, `)
	gateway := &BedrockConfig{Regions: []string{"us-east-1", "us-west-2"},
		Sources: []BedrockCredentialSource{{Name: "a", Credentials: namedBedrockCreds("ONE")}, {Name: "b", Credentials: namedBedrockCreds("TWO")}},
		Transport: bedrockRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			by := signed.FindStringSubmatch(r.Header.Get("Authorization"))
			if by == nil || r.URL.String() != "https://bedrock-runtime."+by[2]+".amazonaws.com/model/m/invoke" || r.Host != r.URL.Host || r.Header.Get("X-Amz-Date") == "" {
				t.Fatalf("%s at %s is signed %v", r.URL, r.Host, r.Header)
			}
			if told := internalHeaders(r.Header); len(told) > 0 || r.Header.Get("X-Claude-Code-Session-Id") != "said" {
				t.Errorf("Bedrock is told %v in %v", told, r.Header)
			}
			if sent, _ := io.ReadAll(r.Body); string(sent) != turn {
				t.Errorf("Bedrock is sent %s", sent)
			}
			asked = append(asked, by[2]+"/"+by[1])
			if len(answers) == 0 {
				return paidAnswer(200, "application/json", []byte(`{"ok":true}`)), nil
			}
			status := answers[0]
			answers = answers[1:]
			return paidAnswer(status, "application/json", []byte(`{"message":"no"}`)), nil
		})}
	ask := func(token string) int {
		asked = nil
		r, client := requestFromHere(http.MethodPost, "/bedrock/model/m/invoke", strings.NewReader(turn)), httptest.NewRecorder()
		r.Header.Set("Authorization", "Bearer "+token)
		saysInternal(r.Header, "m")
		Server{Bedrock: gateway}.Handler().ServeHTTP(client, r)
		return client.Code
	}
	for n, row := range []struct {
		answers []int
		status  int
		asked   string
	}{
		{nil, 200, "us-east-1/ONE"},
		{nil, 200, "us-east-1/TWO"},
		{nil, 200, "us-west-2/ONE"},
		{nil, 200, "us-west-2/TWO"},
		{[]int{429, 503}, 200, "us-east-1/ONE us-east-1/TWO us-west-2/ONE"},
		{[]int{429, 429, 429, 429}, 429, "us-east-1/TWO us-west-2/ONE us-west-2/TWO us-east-1/ONE"},
		{[]int{400}, 400, "us-west-2/ONE"},
	} {
		answers = row.answers
		if status := ask("of the client"); status != row.status || strings.Join(asked, " ") != row.asked {
			t.Errorf("turn %d: %d from %q, want %d from %q", n, status, asked, row.status, row.asked)
		}
	}
	gateway.GatewayToken = "of the gateway"
	if status := ask("of the client"); status != http.StatusUnauthorized || len(asked) > 0 {
		t.Errorf("without the gateway's token: %d, and Bedrock was asked by %q", status, asked)
	}
	if status := ask("of the gateway"); status != http.StatusOK {
		t.Errorf("with it: %d", status)
	}
}

// Claude Code has each command of the auto mode judged by a model that it calls an Opus, with a [1m] that is no name at
// Bedrock, or without it. AWS accounts refuse Opus there, so the judge is Fable, which takes no "disabled" thinking. A turn
// that only quotes the judge's words stays with its Opus.
func TestTheJudgeOfTheAutoModeIsFableAtBedrock(t *testing.T) {
	const judge, opus = `"system":[{"type":"text","text":"You are a security monitor for autonomous AI coding agents."}]`, "us.anthropic.claude-opus-5"
	fable, _ := models.Bedrock(models.Fable)
	for _, row := range []struct {
		model, way, body string
		judged           bool
	}{
		{opus + "%5B1m%5D", "/invoke", `{"max_tokens":64}`, true},
		{opus + "%5B1m%5D", "/invoke", `{` + judge + `,"thinking":{"type":"disabled"}}`, true},
		{opus, "/invoke", `{` + judge + `,"thinking":{"type":"disabled"}}`, true},
		{opus, "/invoke-with-response-stream", `{` + judge + `}`, true},
		{opus, "/invoke", `{"system":"You help.","thinking":{"type":"disabled"},"messages":[{` + judge + `}]}`, false},
	} {
		var asked, sent string
		s := fableStreamTestServer(func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			asked, sent = r.URL.Path, string(body)
			return paidAnswer(200, "application/json", []byte(`{}`)), nil
		})
		s.Handler().ServeHTTP(httptest.NewRecorder(), requestFromHere(http.MethodPost, "/bedrock/model/"+row.model+row.way, strings.NewReader(row.body)))
		wantModel, wantSent := fable, strings.Replace(row.body, `,"thinking":{"type":"disabled"}`, "", 1)
		if !row.judged {
			wantModel, wantSent = opus, row.body
		}
		if asked != "/model/"+wantModel+row.way || sent != wantSent {
			t.Errorf("%s%s %s: Bedrock is asked %s %s, want %s %s", row.model, row.way, row.body, asked, sent, wantModel, wantSent)
		}
	}
}

// Claude keys and Bedrock counted Opus 5.6 a quarter too high and Haiku 5.5 at ten times its price, and Azure and OpenAI's admin
// keys counted each gpt-6 as nothing: four lists of prices, and a new model reached one of them (found 2026-12-28).
func TestEverySpendIsCountedAtTheTablesPrices(t *testing.T) {
	const m = 1_000_000 // as many new, read, written and answered
	day := time.Now().UTC().Format(time.DateOnly)
	check := func(model string, want float64, counted map[string]float64) {
		for where, got := range counted {
			if math.Abs(got-want) > 1e-9 {
				t.Errorf("%s counts $%v for %s, want $%v", where, got, model, want)
			}
		}
	}
	for _, family := range []string{models.Fable, models.Opus, models.Sonnet, models.Haiku} {
		for _, model := range models.Versions(family) {
			p, _, _ := models.PriceOn(model.ID, day)
			bedrock, _ := models.Bedrock(model.ID)
			check(model.ID, p.New+p.Read+p.ShortWrite+p.Output, map[string]float64{
				"a Claude key": claudeAPIListCostUSD(model.ID, tokencount.Usage{InputTokens: 3 * m, CachedInputTokens: m, CacheWriteInputTokens: m, OutputTokens: m}),
				"Bedrock":      bedrockUsage{InputTokens: m, CacheReadTokens: m, CacheWriteTokens: m, OutputTokens: m}.costUSD(bedrock),
			})
		}
	}
	for _, model := range append(models.Versions("gpt-astra"), models.Versions("gpt-sol")...) {
		p, _, _ := models.PriceOn(model.ID, day)
		check(model.ID, p.New+p.Read+p.Output, map[string]float64{
			"Azure":        azureCodexUsage{InputTokens: 2 * m, CachedTokens: m, OutputTokens: m}.costUSD(model.ID),
			"an admin key": accounts.EstimateCostUSD(model.ID, m, m, m),
		})
	}
}

// A provider that is paid by use breaks off in the middle of an answer. Half an
// answer looked like a whole one to the client, which went on with it (known since
// 2026-09-28). Now it sees a failure, and sends the turn again. The half was paid for,
// so the cost log has it.
func TestAPaidAnswerThatBreaksOffLooksBroken(t *testing.T) {
	const model = "us.anthropic.claude-fable-5-2"
	half := string(buildEventStreamFrame(t, `{"type":"message_start","message":{"usage":{"input_tokens":1000000}}}`))
	costs := filepath.Join(t.TempDir(), "bedrock-cost.jsonl")
	breaksOff := func(contentType string) http.RoundTripper {
		return bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}},
				Body: io.NopCloser(io.MultiReader(strings.NewReader(half), iotest.ErrReader(io.ErrUnexpectedEOF)))}, nil
		})
	}
	bedrock := func(contentType string) *BedrockConfig {
		return &BedrockConfig{Regions: []string{"us-east-1"}, Credentials: staticBedrockCreds(), Transport: breaksOff(contentType), CostLogPath: costs}
	}
	azure := azureCodexFallbackServer(t, mustURL(t, "https://azure.example.com/openai/v1"), mustURL(t, "https://chatgpt.example.com"), 0)
	azure.Transport = breaksOff("text/event-stream")
	for _, row := range []struct {
		route, path, body string
		server            Server
		status            int
	}{
		{"Azure", "/responses", `{"model":"gpt-5.6-codex","session_id":"x","input":[]}`, azure, http.StatusOK},
		{"Bedrock, a stream", "/bedrock/model/" + model + "/invoke-with-response-stream", `{}`, Server{Bedrock: bedrock("application/vnd.amazon.eventstream")}, http.StatusOK},
		{"Bedrock, in one piece", "/bedrock/model/m/invoke", `{}`, Server{Bedrock: bedrock("application/json")}, http.StatusOK},
		{"the Fable key", "/v1/messages", `{"model":"claude-fable-5-2","stream":true,"messages":[]}`,
			Server{ClaudeFableAPIKey: "key", Transport: breaksOff("text/event-stream")}, http.StatusOK},
		{"Fable on Bedrock, in one piece", "/v1/messages", `{"model":"claude-fable-5-2","messages":[]}`,
			Server{Bedrock: bedrock("application/json")}, http.StatusServiceUnavailable}, // nothing has reached the client yet
	} {
		t.Run(row.route, func(t *testing.T) {
			if row.path == "/v1/messages" {
				row.server.Accounts = []accounts.Account{{ID: "a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}}
				row.server.MaxBodyBytes, row.server.Sessions = 1<<20, newSessionStore(t)
			}
			daemon := httptest.NewServer(row.server.Handler())
			defer daemon.Close()
			response, err := http.Post(daemon.URL+row.path, "application/json", strings.NewReader(row.body))
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			got, err := io.ReadAll(response.Body)
			if response.StatusCode != row.status || row.status == http.StatusOK && (err == nil || string(got) != half) {
				t.Errorf("%d %q, %v: want %d, and after half an answer a broken connection", response.StatusCode, got, err, row.status)
			}
			if row.route == "Bedrock, a stream" {
				var record bedrockCostRecord
				line, _ := os.ReadFile(costs)
				if _ = json.Unmarshal(line, &record); record.CostUSD == 0 || record.CostUSD != (bedrockUsage{InputTokens: 1_000_000}).costUSD(model) {
					t.Errorf("the cost log says %q", line)
				}
			}
		})
	}
}
