package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/internal/providers"
)

// tryKey sends one short question through the daemon, as a client of that provider would, and says what came back and what it cost.
func (r srRunner) tryKey(ctx context.Context, args []string) error {
	if len(args) == 0 || len(args) > 2 {
		return r.usageError("try-key")
	}
	provider, door, ok := providers.Find(args[0])
	if !ok || door.Speaks != providers.Chat {
		return fmt.Errorf("%s has no key to try so: this asks as OpenAI's chat completions do", args[0])
	}
	model := ""
	if len(args) == 2 {
		model = args[1]
	} else if provider.Models != "" && strings.HasPrefix(models.ForGemini, provider.Models) {
		model = models.ForGemini
	} else {
		return fmt.Errorf("say which model: %s try-key %s <model>", r.programOrSubrouter(), args[0])
	}
	question, err := json.Marshal(map[string]any{"model": model, "messages": []any{map[string]string{"role": "user", "content": "Reply with the single word OK."}}})
	if err != nil {
		return err
	}
	base := codexProxyRootURL(localBaseURL())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+door.Turns(), bytes.NewReader(question))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+cmp.Or(clientTokenFor(base), "any"))
	fmt.Fprintf(r.out, "One short question to %s on your key of %s. It costs money, a fraction of a cent.\n", model, provider.Name)
	began := time.Now()
	response, err := (&http.Client{Timeout: 5 * time.Minute}).Do(request)
	if err != nil {
		return fmt.Errorf("the daemon does not answer at %s: %w", base, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	var answer struct {
		Model   string
		Choices []struct{ Message struct{ Content string } }
		Usage   struct {
			Prompt     int64 `json:"prompt_tokens"`
			Completion int64 `json:"completion_tokens"`
			Total      int64 `json:"total_tokens"`
			Details    struct {
				Cached int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		}
	}
	if response.StatusCode != http.StatusOK || json.Unmarshal(body, &answer) != nil || len(answer.Choices) == 0 {
		fmt.Fprintf(r.out, "FAILED, status %d:\n%s\n", response.StatusCode, strings.TrimSpace(string(body)))
		if response.StatusCode == http.StatusServiceUnavailable {
			return fmt.Errorf("no key of %s could answer. '%s add-key --provider %[1]s' adds one", provider.Name, r.programOrSubrouter())
		}
		return errors.New("the key did not answer")
	}
	used := answer.Usage
	output := max(used.Completion, used.Total-used.Prompt) // thinking is paid as output, and may stand in the total alone
	fmt.Fprintf(r.out, "OK in %s: %s answered %q. Tokens: %d in (%d of them from a cache), %d out, %d of those without thinking.\n", time.Since(began).Round(time.Millisecond),
		cmp.Or(answer.Model, model), strings.TrimSpace(answer.Choices[0].Message.Content), used.Prompt, used.Details.Cached, output, used.Completion)
	if price, _, ok := models.PriceOn(model, time.Now().UTC().Format(time.DateOnly)); ok {
		fmt.Fprintf(r.out, "At the list price that is $%.6f. The bill of the provider counts.\n", (float64(used.Prompt-used.Details.Cached)*price.New+float64(used.Details.Cached)*price.Read+float64(output)*price.Output)/1e6)
	}
	return nil
}
