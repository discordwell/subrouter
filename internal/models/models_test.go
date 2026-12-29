package models

import (
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// adding plays the day on which somebody adds rows to the table.
func adding(t *testing.T, rows []Model, more ...Family) {
	oldTable, oldFamilies := table, families
	t.Cleanup(func() { use(oldTable, oldFamilies) })
	use(append(rows, table...), append(slices.Clone(families), more...))
}

func TestAModelHasThePriceOfItsOwnRowOnTheDay(t *testing.T) {
	first, then := Price{8, 0.80, 10, 16, 40}, Price{8, 0.20, 10, 16, 40}
	adding(t, []Model{{ID: "claude-opus-9-9", From: "2026-10-07", Price: then}, {ID: "claude-opus-9-9", From: "2026-09-28", Price: first}, {ID: "gpt-9.9-sol", Price: first}})
	for _, test := range []struct {
		label, day string
		want       Price
		priced     bool
	}{
		{"claude-opus-9-9", "2026-10-06", first, true},
		{"claude-opus-9-9", "2026-10-07", then, true},
		{"claude-opus-9-9", "2026-09-01", first, true}, // used before the API had it
		{"claude-opus-9-9-20260928:fast", "2026-12-01", Price{16, 0.40, 20, 32, 80}, true},
		{"gpt-9.9-sol-2026-04-23", "2026-12-01", first, true},
		// A version that the table does not name has no price, and not that of an older one.
		{"claude-opus-9-10", "2026-12-01", Price{}, false},
		{"unknown", "2026-12-01", Price{}, false},
	} {
		if got, _, priced := PriceOn(test.label, test.day); got != test.want || priced != test.priced {
			t.Errorf("%s on %s costs %+v (%v), want %+v (%v)", test.label, test.day, got, priced, test.want, test.priced)
		}
	}
}

// A model has another name at each provider and with each client, and a third party's may hold the word of a family.
func TestANameIsReadAsItsSenderSpellsIt(t *testing.T) {
	opus := Versions(Opus)[0].ID
	for name, want := range map[string][2]string{
		"opus":                           {opus, Opus},
		"Opus[1m]":                       {opus, Opus},
		"CLAUDE-OPUS-4-8[1m]":            {"claude-opus-4-8", Opus},
		"claude-opus-4-5-20251101":       {"claude-opus-4-5", Opus},
		"us.anthropic.claude-opus-4-8":   {"claude-opus-4-8", Opus},
		"anthropic/claude-opus-4.6:beta": {"claude-opus-4-6", Opus},
		"claude-opus-5-5-fast":           {"claude-opus-5-5", Opus},
		"arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-haiku-4-5-20251001-v1:0": {"claude-haiku-4-5", SmallPool},
		"claude-3-5-haiku-20241022": {"claude-3-5-haiku", SmallPool},
		"claude-nova-1":             {"claude-nova-1", SmallPool}, // until somebody says what it is
		"third-party-fable-preview": {"third-party-fable-preview", "third-party-fable-preview"},
		"openai/gpt-5.3-codex":      {"gpt-5.3-codex", "openai/gpt-5.3-codex"},
	} {
		if id, _, _ := read(name); id != want[0] || Pool(name) != want[1] {
			t.Errorf("%s is read as %s and spends %s, want %s and %s", name, id, Pool(name), want[0], want[1])
		}
	}
	for name, want := range map[string]string{
		"claude-opus-4-8[1m]":              "us.anthropic.claude-opus-4-8",
		"claude-haiku-4-5":                 "us.anthropic.claude-haiku-4-5-20251001-v1:0",
		"claude-opus-9-9":                  "us.anthropic.claude-opus-9-9",
		"global.anthropic.claude-opus-4-8": "global.anthropic.claude-opus-4-8",
		"some-unknown-id":                  "some-unknown-id",
	} {
		if got, _ := Bedrock(name); got != want {
			t.Errorf("Bedrock calls %s %s, want %s", name, got, want)
		}
	}
}

// The owner, 2026-12-28: "We want to be able to update models easily so we should have a unified 'these are the models' because
// that constantly is changing."
func TestANewModelIsOneRow(t *testing.T) {
	adding(t, []Model{{ID: "claude-opus-9-9", Price: Price{1, 2, 3, 4, 5}}, {ID: "gpt-9.9-sol", Price: Price{1, 2, 3, 4, 5}}}, Family{Name: "claude-nova", OwnLimit: true, StandIn: Opus})
	if got, _ := StandIn("claude-nova-1[1m]"); got != "claude-opus-9-9[1m]" {
		t.Errorf("%q stands in for the new family", got)
	}
	if got, _ := Bedrock("opus"); got != "us.anthropic.claude-opus-9-9" {
		t.Errorf("opus at Bedrock is %s", got)
	}
	if got := Versions(ForWeek)[0].ID; got != "gpt-9.9-sol" {
		t.Errorf("a Codex week starts on %s", got)
	}
	if got := Estimate("gpt-10-sol", "2026-12-28"); got.New != 1 {
		t.Errorf("a gpt that nobody knows is counted at %+v, want what the last one costs", got)
	}
	if Main("claude-nova-1") != "claude-nova" {
		t.Error("the new family can't be a chat's main model")
	}
}

// Some providers put the day into the name that their API takes, and their clients leave it out or not.
func TestARowMayHaveADateInItsName(t *testing.T) {
	price := Price{1, 2, 3, 4, 5}
	adding(t, []Model{{ID: "claude-sonnet-9-20270115", Price: price}, {ID: "gpt-9.9-sol-2027-01-15", Price: price}})
	for _, name := range []string{"claude-sonnet-9-20270115", "claude-sonnet-9[1m]", "sonnet", "us.anthropic.claude-sonnet-9-20270115-v1:0", "gpt-9.9-sol-2027-01-15", "gpt-9.9-sol"} {
		if got, _, priced := PriceOn(name, "2027-01-16"); got != price || !priced {
			t.Errorf("%s costs %+v (%v), want what its row says", name, got, priced)
		}
	}
	if got := Versions(Sonnet)[0].ID; got != "claude-sonnet-9-20270115" {
		t.Errorf("Anthropic is asked for %s, want its own name for it", got)
	}
}

// A version that stands anywhere else is the one that nobody changes: `sr claude-aws --model opus` started Opus 5.5 after 5.6 had
// come out, and four lists of prices contradicted each other (2026-12-28).
func TestNothingElseNamesAModel(t *testing.T) {
	version := regexp.MustCompile(`(?i)\b((claude-)?(fable|opus|sonnet|haiku|mythos)[- ]?\d|gpt-\d|glm-\d|grok-\d|qwen\d|kimi-k?\d)`)
	err := filepath.WalkDir("../..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || filepath.Base(filepath.Dir(path)) == "models" {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files := token.NewFileSet()
		file := files.AddFile(path, -1, len(src))
		var in scanner.Scanner
		in.Init(file, src, nil, 0)
		for {
			at, kind, text := in.Scan()
			if kind == token.EOF {
				return nil
			}
			if kind == token.STRING && version.MatchString(text) {
				t.Errorf("%s names a model: %.80s. Ask internal/models for it, and give table.go its row", files.Position(at), text)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}
