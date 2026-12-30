//go:build edge

package edge

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/models"
)

// What a provider gets is held against what the agent sent (bytes-as-sent): the body to the byte, its length, and the headers
// against those of the same turn on a machine whose own account serves it.

// sentTurn is one turn as its agent sent it. The bodies are here by their hash. fields is that of one whose model subrouter may
// put another one in the place of.
type sentTurn struct {
	turn        string
	size        int
	sum, fields [sha256.Size]byte
	from        int32  // the agent's machine, 0 beside a real process
	kind        string // what the agent asked for, and under which names. Two turns with one kind differ in nothing that a head shows
}

func (w *World) sends(turn string, c *Chat, r *http.Request, body string) {
	sent := sentTurn{turn: turn, size: len(body), sum: sha256.Sum256([]byte(body)),
		kind: r.Method + " " + r.URL.RequestURI() + " " + strings.Join(slices.Sorted(maps.Keys(r.Header)), " ") + r.Header.Get("X-Claude-Code-Agent-Id")}
	if _, ok := models.StandIn(c.model); ok {
		sent.fields = withoutModel([]byte(body))
	}
	if c.from != nil {
		sent.from = c.from.id
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.bodies = append(w.bodies, sent)
}

// withoutModel is the hash of all fields of a body but its model, each to the byte.
func withoutModel(body []byte) [sha256.Size]byte {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(body, &fields)
	delete(fields, "model")
	raw, _ := json.Marshal(fields)
	return sha256.Sum256(raw)
}

// head is how turns of one kind come to a provider.
type head struct {
	kind        string
	home, boxed string // from the agent's own machine, and through another one. "" until one came
}

// asSent holds what a provider got against what the agent sent. w.mu is held.
func (w *World) asSent(a *Account, turn string, r *http.Request, came string, body []byte) {
	for _, sent := range slices.Backward(w.bodies) {
		if sent.turn != turn {
			continue
		}
		if sent.sum != sha256.Sum256(body) && sent.fields != withoutModel(body) {
			w.judge.broke(bytesAsSent, "the provider got %d bytes of %s, whose agent sent %d, or others", len(body), turn, sent.size)
		}
		if len(r.TransferEncoding) > 0 || r.ContentLength != int64(len(body)) {
			w.judge.broke(bytesAsSent, "the provider is told a length of %d and %q for the %d bytes of %s", r.ContentLength, r.TransferEncoding, len(body), turn)
		}
		if sent.from == 0 {
			return
		}
		i := slices.IndexFunc(w.heads, func(h head) bool { return h.kind == sent.kind })
		if i < 0 {
			i = len(w.heads)
			w.heads = append(w.heads, head{kind: sent.kind})
		}
		h := &w.heads[i]
		if a.machine == sent.from {
			h.home = came
		} else {
			h.boxed = came
		}
		if h.home != "" && h.boxed != "" {
			if w.held++; h.home != h.boxed {
				w.judge.broke(bytesAsSent, "through another machine a turn comes to the provider as\n%s\nand from its agent's own as\n%s", h.boxed, h.home)
			}
		}
		return
	}
}

// ofAnAccount is the headers whose words are the account's or the body's, so that only their names are compared.
var ofAnAccount = []string{"authorization", "chatgpt-account-id", "content-length"}

// headOf is the first line and the headers of a request as they came, in their order and in their letters.
func headOf(r *http.Request) string {
	c, _ := r.Context().Value(wireKey{}).(*wire)
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	text, _, _ := strings.Cut(string(c.came), "\r\n\r\n")
	c.came = c.came[:0]
	lines := strings.Split(text, "\r\n")
	for i, line := range lines {
		if name, _, ok := strings.Cut(line, ":"); ok && slices.Contains(ofAnAccount, strings.ToLower(name)) {
			lines[i] = name
		}
	}
	return strings.Join(lines, "\n")
}

// wire is a connection to a provider that remembers how the request on it began: net/http gives all headers the same letters.
type wire struct {
	net.Conn
	mu    sync.Mutex
	came  []byte
	asked bool // something came
	since time.Time
	world *World
}

func (c *wire) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	c.came = append(c.came, p[:min(n, max(0, 16<<10-len(c.came)))]...)
	c.asked = c.asked || n > 0
	unused := err != nil && !c.asked && time.Since(c.since) < time.Second // one that the program keeps for later stays open
	c.mu.Unlock()
	if unused {
		c.world.only("a connection to " + c.Conn.(*tls.Conn).ConnectionState().ServerName)
	}
	return n, err
}

type wireKey struct{}

func withWire(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, wireKey{}, c)
}

// wires is a provider's door.
type wires struct {
	net.Listener
	config *tls.Config
	world  *World
}

func (l wires) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &wire{Conn: tls.Server(c, l.config), world: l.world, since: time.Now()}, nil
}
