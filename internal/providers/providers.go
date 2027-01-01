// Package providers is the providers beside Claude and Codex: those that take a key, and Kimi and Grok
// by login too. Each is a row of facts in table.go. What a row leaves out goes by a common rule.
package providers

import (
	"cmp"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/discordwell/subrouter/account"
)

// Provider is one company as the router sees it.
type Provider struct {
	Name    account.Provider
	Also    []string // other names that people type
	Models  string   // how its bare model names begin: "glm-"
	Slash   bool     // its models are called vendor/model, so the word before the slash names no provider
	Pays    string   // how it charges, as sr status says it
	KeyPage string   // the page, behind its address, that opens for a good key alone. "": /models. NotAsked: a key shows by its turns whether it is good
	Doors   []Door

	// Prepare adds what the provider wants beside the login, which is on the request as Bearer. nil: nothing.
	Prepare func(h http.Header, a account.Account, model string)
	// Read says what an answer means. nil: Common.
	Read func(Answer) Reading
	// Wire changes each try and its answer where the provider wants another form than a client of it speaks. nil: nothing.
	Wire func(http.RoundTripper) http.RoundTripper
}

// NotAsked is the KeyPage of a provider to which the daemon sends nothing but its clients' turns.
const NotAsked = "-"

// Door is an address at this machine and where it leads.
type Door struct {
	Path   string   // the first part of the address here, and what a chat behind it is stored under
	Also   []string // other names of this door, where a provider has two
	Key    string   // where a turn with a key goes, with the version if the provider's address has one
	Login  string   // the same for somebody who signed in, where it differs
	Speaks Speech   // what a lease tells a program to speak here

	at *url.URL // the address of a provider that somebody declared
}

// Speech is one of the forms of a request that several providers share.
type Speech int

const (
	Chat     Speech = iota // OpenAI's chat completions
	Messages               // Anthropic's messages
)

// Turns is the one address under the door at which a program asks for a turn.
func (d Door) Turns() string {
	if d.Speaks == Messages {
		return "/" + d.Path + "/v1/messages"
	}
	return "/" + d.Path + "/chat/completions"
}

// Setting names the address in the flags of serve (--NAME-upstream) and in Set.
func (d Door) Setting(login bool) string {
	if login && d.Login != "" {
		return d.Path + "-subscription"
	}
	return d.Path
}

// Set is the address behind each door, by Setting. serve fills it from its flags, whose defaults are the
// table's.
type Set map[string]*url.URL

// Address is where a try goes, up to what the client asks for behind the door. It is nil where nobody set
// one: a key must never go to the vendor because its gateway was forgotten, nor a test's request.
func (d Door) Address(set Set, login bool) *url.URL {
	if d.at != nil {
		return d.at
	}
	return set[d.Setting(login)]
}

var versioned = regexp.MustCompile(`/v[0-9]+(beta/openai)?/?$`)

// Behind is what a client asked for behind the door. Every client sends /v1, and it is dropped where the
// provider's address ends in a version of its own, which at Z.AI is /v4 and at Google /v1beta/openai.
func (d Door) Behind(path string, address *url.URL) string {
	rest := path
	if after, ok := strings.CutPrefix(path, "/"+d.Path); ok && (after == "" || after[0] == '/') {
		rest = after
	}
	if after, ok := strings.CutPrefix(rest, "/v1"); ok && (after == "" || after[0] == '/') && address != nil && versioned.MatchString(address.Path) {
		rest = after
	}
	return cmp.Or(rest, "/")
}

// Authorize puts the login on a request, in place of whatever the client brought.
func (p Provider) Authorize(h http.Header, a account.Account, model string) {
	h.Set("Authorization", a.AuthorizationHeader())
	h.Del("X-Api-Key")
	if p.Prepare != nil {
		p.Prepare(h, a, model)
	}
}

// What reads an answer of this provider.
func (p Provider) What(a Answer) Reading {
	if p.Read != nil {
		return p.Read(a)
	}
	return Common(a)
}

var (
	mu       sync.RWMutex
	declared []Provider // what somebody declared at the start of serve
	frozen   bool
)

// All is the table, and behind it what somebody declared.
func All() []Provider {
	mu.RLock()
	defer mu.RUnlock()
	return append(slices.Clip(Table), declared...)
}

// Find is the provider and the door that a name means: its own, another one of it, or that of a door.
func Find[Name ~string](name Name) (Provider, Door, bool) { return findIn(All(), string(name)) }

func findIn(rows []Provider, name string) (Provider, Door, bool) {
	at := strings.ToLower(strings.TrimSpace(name))
	for _, p := range rows {
		for _, d := range p.Doors {
			if at == d.Path || slices.Contains(d.Also, at) {
				return p, d, true
			}
		}
		if at == string(p.Name) || slices.Contains(p.Also, at) {
			return p, p.Doors[0], true
		}
	}
	return Provider{}, Door{}, false
}

// PaidKey is whether the account is a key of a provider whose plans the pool holds, Anthropic or OpenAI. It costs money by use beside
// them. A key of a provider of the table is how that provider is reached at all, so whoever chose the provider chose the key.
func PaidKey(a account.Account) bool {
	_, _, inTable := Find(a.Provider)
	return a.AuthMode == account.AuthModeAPIKey && !inTable
}

// Behind is the provider and the door that an address at this machine leads to.
func Behind(path string) (Provider, Door, bool) {
	first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	for _, p := range All() {
		for _, d := range p.Doors {
			if d.Path == first {
				return p, d, true
			}
		}
	}
	return Provider{}, Door{}, false
}

// ForModel is the provider that a bare model name belongs to.
func ForModel(model string) (Provider, bool) {
	model = strings.ToLower(model)
	for _, p := range All() {
		if p.Models != "" && strings.HasPrefix(model, p.Models) {
			return p, true
		}
	}
	return Provider{}, false
}

// Declared is a provider that this build has no row for: its name and address are all that is needed
// where it speaks as OpenAI does.
type Declared struct {
	Name    string
	Address string
	Also    []string
}

// ParseDeclared reads name=https://host/v1, or name|another=https://host/v1.
func ParseDeclared(value string) (Declared, error) {
	name, address, found := strings.Cut(value, "=")
	if !found {
		return Declared{}, fmt.Errorf("openai-compatible provider %q must be name=BASE_URL", value)
	}
	names := strings.Split(name, "|")
	return Declared{Name: names[0], Also: names[1:], Address: address}, nil
}

// Declare sets what somebody declared, in place of what was declared before. Once a daemon serves
// (Freeze) nothing may change under a turn.
func Declare(given []Declared) error {
	var rows []Provider
	taken := map[string]bool{}
	for _, item := range given {
		address, err := parseAddress(item)
		if err != nil {
			return err
		}
		var names []string
		for i, name := range append([]string{item.Name}, item.Also...) {
			name = strings.ToLower(strings.TrimSpace(name))
			switch _, _, builtIn := findIn(Table, name); {
			case name == "" && i > 0:
				continue
			case !nameForm.MatchString(name):
				return fmt.Errorf("openai-compatible provider name %q must be 1-63 characters, start with a letter or digit, and use only lowercase letters, digits, '.', '_', or '-'", name)
			case reserved[name]:
				return fmt.Errorf("openai-compatible provider %q claims the reserved name %q", item.Name, name)
			case builtIn:
				return fmt.Errorf("openai-compatible provider %q claims %q, which a built-in provider already uses", item.Name, name)
			case taken[name]:
				return fmt.Errorf("openai-compatible provider name %q is declared twice", name)
			}
			taken[name] = true
			names = append(names, name)
		}
		rows = append(rows, Provider{Name: account.Provider(names[0]), Also: names[1:], Doors: []Door{{Path: names[0], Key: address.String(), at: address}}})
	}
	slices.SortFunc(rows, func(a, b Provider) int { return cmp.Compare(a.Name, b.Name) })
	mu.Lock()
	defer mu.Unlock()
	if frozen && !reflect.DeepEqual(rows, declared) {
		return fmt.Errorf("openai-compatible providers cannot change after serving starts")
	}
	declared = rows
	return nil
}

// Freeze keeps what is declared from now on.
func Freeze() {
	mu.Lock()
	frozen = true
	mu.Unlock()
}

// ResetForTest forgets what was declared, for a test that serves more than once in a process.
func ResetForTest() {
	mu.Lock()
	declared, frozen = nil, false
	mu.Unlock()
}

// MayDeclare is whether a daemon could have been told of a provider with this name, which sr on another
// machine does not know.
func MayDeclare(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	_, _, builtIn := findIn(Table, name)
	return nameForm.MatchString(name) && !reserved[name] && !builtIn
}

// reserved are names of Claude and Codex, and the first parts of addresses that are something else here.
var reserved = map[string]bool{
	"apikey": true, "codex": true, "openai": true, "openai-codex": true, "claude": true, "anthropic": true, "bedrock": true, "antigravity": true,
	"internal": true, "_subrouter": true, "t": true, "v1": true, "backend-api": true, "messages": true, "responses": true, "chat": true, "completions": true,
	"embeddings": true, "models": true, "alpha": true, "ps": true, "plugins": true,
}

// The name becomes part of a file's, which has 255 bytes with what stands around it.
var nameForm = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func parseAddress(item Declared) (*url.URL, error) {
	at, err := url.Parse(strings.TrimSpace(item.Address))
	switch {
	case err != nil:
		return nil, fmt.Errorf("openai-compatible provider %q has an unparseable base URL: %w", item.Name, err)
	case at.Scheme != "http" && at.Scheme != "https" || at.Host == "":
		return nil, fmt.Errorf("openai-compatible provider %q needs a base URL with http or https and a host", item.Name)
	case at.User != nil:
		return nil, fmt.Errorf("openai-compatible provider %q base URL must not contain userinfo", item.Name)
	}
	if err := Safe(item.Name, at); err != nil {
		return nil, fmt.Errorf("openai-compatible provider %q: %w", item.Name, err)
	}
	return at, nil
}

// Safe refuses an address to which a login would go in the clear: http is for this machine alone.
func Safe(name string, at *url.URL) error {
	if at == nil || strings.EqualFold(at.Scheme, "https") && at.Hostname() != "" {
		return nil
	}
	if at.Hostname() == "" {
		return fmt.Errorf("credential-bearing upstream %s must include a host", name)
	}
	ip := net.ParseIP(at.Hostname())
	if strings.EqualFold(at.Scheme, "http") && (strings.EqualFold(at.Hostname(), "localhost") || ip != nil && ip.IsLoopback()) {
		return nil
	}
	return fmt.Errorf("credential-bearing upstream %s must use HTTPS, except HTTP on loopback", name)
}
