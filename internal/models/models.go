package models

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
)

// FastSuffix ends the label of a turn in Claude's fast mode, which costs twice as much.
const FastSuffix = ":fast"

var (
	revision  = regexp.MustCompile(`-v\d+(:\d+)?$`)         // of claude-haiku-4-5-20251001-v1:0, at Bedrock
	snapshot  = regexp.MustCompile(`-\d{4}-?\d{2}-?\d{2}$`) // of claude-haiku-4-5-20251001 and gpt-5.5-2026-04-23
	firstWord = regexp.MustCompile(`^(?:claude )?[a-z]+`)   // of "Fable" and of "Claude Opus 5.6"
)

// read takes a name as somebody spelled it to what the model's own provider calls it. suffix is a bracketed end such as [1m], as
// it came. The word of a family ("opus") is its model in use. Bedrock says us.anthropic.claude-opus-5-6 or an ARN that ends so,
// OpenRouter anthropic/claude-opus-5.6:beta, and Foundry claude-opus-5-5-fast.
func read(name string) (id, suffix string, fast bool) {
	id, fast = strings.CutSuffix(strings.TrimSpace(name), FastSuffix)
	if i := strings.IndexByte(id, '['); i >= 0 {
		id, suffix = id[:i], id[i:]
	}
	id = strings.ToLower(id[strings.LastIndexByte(id, '/')+1:])
	if _, own, ok := strings.Cut(id, "anthropic."); ok {
		id = own
	}
	id, _, _ = strings.Cut(revision.ReplaceAllString(id, ""), ":")
	if word, _, _ := strings.Cut(id, "-"); slices.ContainsFunc(families, func(f Family) bool { return f.Word == word }) {
		id = "claude-" + id
	}
	if strings.HasPrefix(id, "claude-") {
		own, foundry := strings.CutSuffix(strings.ReplaceAll(id, ".", "-"), "-fast")
		id, fast = own, fast || foundry
	}
	if listed[id] == "" {
		id = snapshot.ReplaceAllString(id, "")
	}
	id = cmp.Or(listed[id], id)
	if inUse := Versions(id); len(inUse) > 0 {
		id = inUse[0].ID
	}
	return id, suffix, fast
}

// listed is the ID of each row, by itself and without the date of a snapshot.
var listed map[string]string

// familyOf is the family that an ID names: claude-opus of claude-opus-5-6, gpt-sol of gpt-6.2-sol. Of a Claude name the first
// word counts, and of any other all that is no version.
func familyOf(id string) string {
	var words []string
	for word := range strings.SplitSeq(id, "-") {
		if word = strings.TrimRight(word, ".0123456789"); word != "" {
			words = append(words, word)
		}
	}
	if len(words) > 2 && words[0] == "claude" {
		words = words[:2]
	}
	return strings.Join(words, "-")
}

// versions are the models of each family, by its name.
var versions map[string][]Model

// Versions are the models of a family, the one in use first. Nobody changes the list.
func Versions(family string) []Model { return versions[family] }

// Listed reports whether the table has the model itself, and not only its family.
func Listed(model string) bool {
	_, _, ok := PriceOn(model, "")
	return ok
}

// PriceOn is the price of exactly this model on a day (2006-01-02), and the day from which it holds. A model that the table does
// not have has none, and not that of an older one.
func PriceOn(model, day string) (price Price, from string, ok bool) {
	id, _, fast := read(model)
	for _, row := range table {
		// Of several rows the latest that is not after the day counts, and the first one before that.
		if row.ID == id && (!ok || from > day && row.From < from || row.From <= day && row.From > from) {
			price, from, ok = row.Price, row.From, true
		}
	}
	if fast {
		price = Price{2 * price.New, 2 * price.Read, 2 * price.ShortWrite, 2 * price.LongWrite, 2 * price.Output}
	}
	return price, from, ok
}

// Estimate is PriceOn for a budget that must not take a new model for a free one: that of the model in use of its family, where
// the table does not have it. It is nothing where the table does not have the family either.
func Estimate(model, day string) Price {
	if price, _, ok := PriceOn(model, day); ok {
		return price
	}
	id, _, _ := read(model)
	price, _, _ := PriceOn(familyOf(id), day)
	return price
}

// Bedrock is what a Claude model is called there, and the suffix that a client added. A name that is Bedrock's own stays, and so
// does one that is no Claude model's.
func Bedrock(model string) (id, suffix string) {
	id, suffix, _ = read(model)
	own := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(model), suffix))
	if !strings.HasPrefix(id, "claude-") || strings.Contains(strings.ToLower(own), "anthropic.") {
		return own, suffix
	}
	for _, row := range table {
		if row.ID == id && row.Bedrock != "" {
			return "us." + row.Bedrock, suffix
		}
	}
	return "us.anthropic." + id, suffix
}

// BedrockQuota is the code of a model's tokens per minute at Bedrock, "" where the table does not have it.
func BedrockQuota(model string) string {
	id, _, _ := read(model)
	for _, row := range table {
		if row.ID == id && row.Quota != "" {
			return row.Quota
		}
	}
	return ""
}

// Of is the family of a Claude model, and whether the table has it. A model of another provider has none.
func Of(model string) (family Family, known bool) {
	id, _, _ := read(model)
	if !strings.HasPrefix(id, "claude-") {
		return Family{}, false
	}
	name := familyOf(id)
	for _, all := range [][]Family{Families(), families} { // the small ones stand in the second alone
		if i := slices.IndexFunc(all, func(f Family) bool { return f.Name == name }); i >= 0 {
			return all[i], true
		}
	}
	family = unknown
	family.Name = name
	return family.named(), false
}

// larger are Claude's families but the small ones, in the order of their columns. Those that only a provider's page has named
// come last (Limited).
var larger atomic.Pointer[[]Family]

func init() { use(table, families) }

// use takes the rows of the table.
func use(rows []Model, named []Family) {
	table, versions, families, listed = rows, map[string][]Model{}, nil, map[string]string{}
	for _, row := range rows {
		listed[row.ID] = row.ID
	}
	for _, row := range rows {
		undated := snapshot.ReplaceAllString(row.ID, "")
		listed[undated] = cmp.Or(listed[undated], row.ID)
		family := familyOf(row.ID)
		if !slices.ContainsFunc(versions[family], func(m Model) bool { return m.ID == row.ID }) {
			versions[family] = append(versions[family], row)
		}
	}
	for _, row := range named {
		families = append(families, row.named())
	}
	all := slices.DeleteFunc(slices.Clone(families), func(f Family) bool { return f.Small })
	larger.Store(&all)
}

// named is a family with each name that follows from its own.
func (f Family) named() Family {
	f.Word = strings.TrimPrefix(f.Name, "claude-")
	f.Title = strings.ToUpper(f.Word[:1]) + f.Word[1:]
	f.Header, f.Window, f.Clears = cmp.Or(f.Header, "7d_"+f.Word), cmp.Or(f.Window, f.Word+"-weekly"), cmp.Or(f.Clears, "seven_day_"+f.Word)
	return f
}

// Families are Claude's families but the small ones, in the order of their columns. Nobody changes the list.
func Families() []Family { return *larger.Load() }

// Limited is the family of which a provider's page shows a limit, by the name that it has there, such as Fable or Opus 5.6. A
// family that the table does not have is known from then on, and no small one: its turns and its limit find each other before
// anybody has written a row.
func Limited(shown string) (Family, bool) {
	word := strings.TrimPrefix(firstWord.FindString(strings.ToLower(strings.TrimSpace(shown))), "claude ")
	if word == "" {
		return Family{}, false
	}
	for {
		family, known := Of("claude-" + word)
		if known || family.Name == "" {
			return family, known
		}
		before := larger.Load()
		all := append(slices.Clone(*before), Family{Name: family.Name}.named())
		larger.CompareAndSwap(before, &all)
	}
}

// WithOwnLimit are the families of which every account has a limit of their own.
func WithOwnLimit() []Family {
	return slices.DeleteFunc(slices.Clone(Families()), func(f Family) bool { return !f.OwnLimit })
}

// WithWindow is the family whose own limit a usage window is.
func WithWindow(name string) (Family, bool) {
	all := Families()
	i := slices.IndexFunc(all, func(f Family) bool { return f.Window == name })
	if i < 0 {
		return Family{}, false
	}
	return all[i], true
}

// Pool is the quota that a model spends, by its name in sessions.json and between machines: a Claude model's family, and the
// name itself of any other.
func Pool(model string) string {
	family, _ := Of(model)
	switch {
	case family.Name == "":
		return model
	case family.Small:
		return SmallPool
	}
	return family.Name
}

// Main is Pool of a model that can be a chat's main one, and "" for any other. Claude Code sends small requests on the main
// thread between turns (titles, summaries), and only their model tells them from a turn of the chat.
func Main(model string) string {
	if family, _ := Of(model); !family.Small {
		return family.Name
	}
	return ""
}

// StandIn is the model that serves a chat on when no account has any left of the one that it asks for, with the suffix that the
// client gave. It is the one in use, whatever version ran out: families do not come out in lockstep, so the same number may not
// exist.
func StandIn(model string) (string, bool) {
	family, _ := Of(model)
	if family.StandIn == "" {
		return "", false
	}
	_, suffix, _ := read(model)
	return Versions(family.StandIn)[0].ID + suffix, true
}
