package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/proxy"
)

// Where the turns that no Codex account can take go, by what somebody set: to each address in the form that Codex asks, with its key
// and the names that its models have there. Nothing set, and the switch, leave them with the pool. A wrong address would answer 404 to
// each turn, so serve does not start with one, nor with half of the settings. A key goes in the clear to this machine alone.
func TestWhereAzureTakesTheTurnsOfCodex(t *testing.T) {
	folder := t.TempDir()
	keyFile, both, broken := filepath.Join(folder, "key"), filepath.Join(folder, "both.json"), filepath.Join(folder, "broken.json")
	putFile(t, keyFile, "sk-from-file\n")
	putFile(t, broken, `{"endpoints":[{"base_url":"https://east.openai.azure.com"}]}`)
	putFile(t, both, `{"models":["gpt-5.6*"],"endpoints":[
		{"name":"eastus2","base_url":"https://east.openai.azure.com","api_key":"key-east","deployments":{"gpt-5.6-codex":"codex"},"default_deployment":"old"},
		{"name":"openai","base_url":"https://api.openai.com/v1","api_key_file":"`+keyFile+`"}]}`)
	const endpoint, azure = "SUBROUTER_AZURE_CODEX_ENDPOINT", "https://res.openai.azure.com"
	const key, disabled, file = "SUBROUTER_AZURE_CODEX_API_KEY", "SUBROUTER_AZURE_CODEX_DISABLED", "SUBROUTER_AZURE_CODEX_CONFIG_FILE"
	const refused = "refused"
	type set map[string]string
	at := func(address string) set { return set{endpoint: address, key: "k"} }
	const v1 = "https://res.openai.azure.com/openai/v1"
	for name, test := range map[string]struct {
		set  set
		goes string // each address with its key, "" for the pool alone
	}{
		"nothing":                          {nil, ""},
		"an address without a key":         {set{endpoint: azure}, refused},
		"a key without an address":         {set{key: "k"}, refused},
		"a key in a file":                  {set{endpoint: azure, key + "_FILE": keyFile}, v1 + " sk-from-file"},
		"the address of the portal":        {at(azure), v1 + " k"},
		"with a slash":                     {at(azure + "/"), v1 + " k"},
		"with half of the path":            {at(azure + "/openai"), v1 + " k"},
		"the address of the documentation": {at(azure + "/openai/v1/"), v1 + " k"},
		"a path that Azure does not have":  {at(azure + "/v1"), refused},
		"no address":                       {at("not a url"), refused},
		"in the clear":                     {at("http://res.openai.azure.com"), refused},
		"in the clear on this machine":     {at("http://127.0.0.1:8080"), "http://127.0.0.1:8080/openai/v1 k"},
		"in the clear on localhost":        {at("http://localhost:8080/openai/v1"), "http://localhost:8080/openai/v1 k"},
		"a file":                           {set{file: both}, "https://east.openai.azure.com/openai/v1 key-east, https://api.openai.com/v1 sk-from-file"},
		"a file without a key":             {set{file: broken}, refused},
		"a file that is not there":         {set{file: "/nonexistent"}, refused},
		"switched off":                     {set{endpoint: azure, key: "k", disabled: "YES"}, ""},
		"switched off, with a file":        {set{file: "/nonexistent", disabled: "1"}, ""},
		"a word that is no yes":            {set{endpoint: azure, key: "k", disabled: "no"}, v1 + " k"},
		"names that are none":              {set{endpoint: azure, key: "k", "SUBROUTER_AZURE_CODEX_DEPLOYMENTS": "gpt-5.6-codex"}, refused},
	} {
		t.Run(name, func(t *testing.T) {
			for _, setting := range []string{"ENDPOINT", "API_KEY", "API_KEY_FILE", "CONFIG_FILE", "DISABLED", "DEPLOYMENTS", "DEFAULT_DEPLOYMENT", "MODELS"} {
				t.Setenv("SUBROUTER_AZURE_CODEX_"+setting, test.set["SUBROUTER_AZURE_CODEX_"+setting])
			}
			config, err := azureCodexConfigFromEnvironment()
			var goes []string
			if config != nil {
				for _, to := range config.Endpoints {
					goes = append(goes, to.BaseURL.String()+" "+to.APIKey)
				}
			}
			if got := strings.Join(goes, ", "); (err != nil) != (test.goes == refused) || err == nil && got != test.goes {
				t.Errorf("they go to %q (%v), want %q", got, err, test.goes)
			}
		})
	}
	const names, fallback, models = "SUBROUTER_AZURE_CODEX_DEPLOYMENTS", "SUBROUTER_AZURE_CODEX_DEFAULT_DEPLOYMENT", "SUBROUTER_AZURE_CODEX_MODELS"
	for name, test := range map[string]struct {
		set                set
		called, there, all string // the address, a model there, and one that it has no name for
	}{
		"by variables":         {set{endpoint: azure, key: "k", names: "gpt-5.6-codex=codex, a=b", fallback: "old", models: " gpt-5.6* ,"}, "res.openai.azure.com", "codex", "old"},
		"for each other alone": {set{endpoint: azure, key: "k", fallback: "old", models: "gpt-5.6*"}, "res.openai.azure.com", "", "old"},
		"by a file":            {set{file: both}, "eastus2", "codex", "old"},
	} {
		t.Run(name, func(t *testing.T) {
			for setting, value := range test.set {
				t.Setenv(setting, value)
			}
			config, err := azureCodexConfigFromEnvironment()
			if err != nil {
				t.Fatal(err)
			}
			if to := config.Endpoints[0]; to.Name != test.called || to.Deployments["gpt-5.6-codex"] != test.there || to.Deployments[proxy.AzureCodexDefaultDeploymentKey] != test.all || len(config.Models) != 1 || config.Models[0] != "gpt-5.6*" {
				t.Errorf("at %s the models are called %v, and it takes %q", to.Name, to.Deployments, config.Models)
			}
		})
	}
}

// sr az codex runs Codex with the header that has the router send each turn to Azure (internal/proxy reads it). Azure speaks no
// WebSocket, so Codex may not begin one. sr az itself reads what comes back, whole or as a stream.
func TestSrAzGoesToAzure(t *testing.T) {
	args := providerCodexArgs([]string{"exec", "hello"}, "http://127.0.0.1:31415/v1", "azure", false)
	for _, want := range []string{`"X-Subrouter-Azure"="force"`, "supports_websockets=false", `base_url="http://127.0.0.1:31415/v1"`} {
		if line := strings.Join(args, " "); args[0] != "exec" || !strings.Contains(line, want) {
			t.Errorf("no %s: codex %s", want, line)
		}
	}
	const answer = `{"object":"response","model":"gpt-5.3-codex","usage":{"input_tokens":1738,"output_tokens":5,"input_tokens_details":{"cached_tokens":1536}},"output":[{"type":"message","content":[{"type":"output_text","text":"OK"}]}]}`
	for _, body := range []string{answer, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + answer + "}\n\n"} {
		if got := azResponseSummary([]byte(body)); got.Model != "gpt-5.3-codex" || got.InputTokens != 1738 || got.CachedTokens != 1536 || got.OutputTokens != 5 || got.Text != "OK" {
			t.Errorf("of %s it reads %+v", body, got)
		}
	}
}
