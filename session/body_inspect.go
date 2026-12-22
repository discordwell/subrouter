package session

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// bodyField is a set of things the extractors ask of a request body.
type bodyField uint8

const (
	bodyID bodyField = 1 << iota
	bodyModel
	bodyServiceTier
	bodySize

	everyBodyField = bodyID | bodyModel | bodyServiceTier | bodySize
)

// bodyInspection is what has been read out of a request body so far. A field
// that is not in known has not been looked for far enough.
type bodyInspection struct {
	known bodyField
	// id is empty when the body names no session.
	id          string
	model       string
	serviceTier string
	// size is the decoded body's length in bytes; the wire length, a lower
	// bound, when the body was too large to decode whole or did not decode;
	// zero when it is unknown.
	size int64
}

// add takes the fields of next that are not known yet.
func (i *bodyInspection) add(next bodyInspection) {
	fresh := next.known &^ i.known
	if fresh&bodyID != 0 {
		i.id = next.id
	}
	if fresh&bodyModel != 0 {
		i.model = next.model
	}
	if fresh&bodyServiceTier != 0 {
		i.serviceTier = next.serviceTier
	}
	if fresh&bodySize != 0 {
		i.size = next.size
	}
	i.known |= fresh
}

type bodyInspectionKey struct {
	wireLimit       int64
	contentEncoding string
}

// inspectionCache answers each question about one body once.
type inspectionCache struct {
	key   bodyInspectionKey
	found bodyInspection
}

func (c *inspectionCache) inspect(wire []byte, key bodyInspectionKey, want bodyField) bodyInspection {
	if c.key != key {
		*c = inspectionCache{key: key}
	}
	if want&^c.found.known != 0 {
		c.found.add(inspectWire(wire, key, want))
	}
	return c.found
}

// inspectedBody replaces a request body that is not kept whole (Body) once the
// extractors have looked at it.
// It replays the prefetched wire bytes and then the rest of the original body,
// so whoever forwards the request reads exactly what the client sent. It also
// remembers what the extractors found: the proxy handler asks for the session
// id and the model several times per request, and decoding and parsing a long
// conversation for each question used to dominate the request's CPU cost.
//
// The cache lives on the body rather than on the request context so that it
// cannot outlive the bytes it describes: a caller that replaces r.Body gets a
// fresh inspection, and one that starts reading it (for example to forward it)
// is never answered from bytes it has already moved past. Clones made with
// r.Clone share the body and so share the cache.
type inspectedBody struct {
	mu      sync.Mutex
	rest    io.ReadCloser
	wire    []byte
	offset  int
	eof     bool  // rest reached EOF while prefetching; wire holds the whole body
	failed  bool  // rest failed while prefetching
	err     error // that failure, replayed after the buffered bytes
	started bool  // a consumer has read from the body

	inspections inspectionCache
}

func (b *inspectedBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.started = true
	if b.offset < len(b.wire) {
		n := copy(p, b.wire[b.offset:])
		b.offset += n
		if b.offset == len(b.wire) {
			b.wire, b.offset = nil, 0
		}
		return n, nil
	}
	if b.err != nil {
		// The body broke while it was prefetched. Report that instead of
		// reading on, so a truncated body is never forwarded as complete.
		return 0, b.err
	}
	return b.rest.Read(p)
}

func (b *inspectedBody) Close() error {
	return b.rest.Close()
}

// ensureWire prefetches until the body is complete or more than limit bytes
// are buffered. The caller holds b.mu and the body has not been read yet.
func (b *inspectedBody) ensureWire(limit int64) {
	if b.eof || b.failed || int64(len(b.wire)) > limit {
		return
	}
	want := limit + 1 - int64(len(b.wire))
	more, err := io.ReadAll(io.LimitReader(b.rest, want))
	if b.wire == nil {
		b.wire = more
	} else {
		b.wire = append(b.wire, more...)
	}
	if err != nil {
		b.failed = true
		b.err = err
		return
	}
	if int64(len(more)) < want {
		b.eof = true
	}
}

func (b *inspectedBody) inspect(key bodyInspectionKey, want bodyField) bodyInspection {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureWire(key.wireLimit)
	if b.failed {
		return bodyInspection{}
	}
	return b.inspections.inspect(b.wire, key, want)
}

// inspectRequestBody returns what the request body says of the wanted fields,
// and of any other it came across. Each question is answered once per request:
// a later one reuses the answers as long as nobody has started reading the
// body.
//
// A body kept whole (Body) is read in place. Of any other, up to
// max(maxBodyBytes, modelScanMaxBodyBytes) wire bytes are buffered, and one
// larger than that gets no session id, and its model from a textual scan of
// the buffered prefix.
func inspectRequestBody(r *http.Request, maxBodyBytes int64, want bodyField) bodyInspection {
	if r == nil || r.Body == nil || maxBodyBytes <= 0 {
		return bodyInspection{}
	}
	if contentType := r.Header.Get("Content-Type"); !strings.Contains(contentType, "json") {
		return bodyInspection{}
	}
	encoding := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	if whole := BodyFrom(r.Body); whole != nil {
		return whole.inspect(encoding, want)
	}
	body, ok := r.Body.(*inspectedBody)
	if ok {
		body.mu.Lock()
		started := body.started
		body.mu.Unlock()
		ok = !started
	}
	if !ok {
		body = &inspectedBody{rest: r.Body}
		r.Body = body
	}
	return body.inspect(bodyInspectionKey{max(maxBodyBytes, modelScanMaxBodyBytes), encoding}, want)
}

func inspectWire(wire []byte, key bodyInspectionKey, want bodyField) bodyInspection {
	if int64(len(wire)) > key.wireLimit {
		// Too large to hold whole: scan the raw prefix for a model field, which
		// still finds it in an uncompressed body.
		return scanJSONFields(wire[:key.wireLimit], int64(len(wire)), want)
	}
	decoded, truncated := decodeRequestBody(wire, key.contentEncoding)
	if decoded == nil {
		// Undecodable: nothing to extract, but the wire length still bounds
		// the body's size from below.
		return bodyInspection{known: everyBodyField, size: int64(len(wire))}
	}
	if key.contentEncoding != "" && key.contentEncoding != "identity" {
		// Decoding costs more than reading, so it is done once for every field.
		want = everyBodyField
	}
	size := int64(len(decoded))
	if want == bodySize {
		return bodyInspection{known: bodySize, size: size}
	}
	if !truncated {
		if found, ok := walkJSONFields(decoded, want); ok {
			found.known |= bodySize
			found.size = size
			return found
		}
	}
	return scanJSONFields(decoded, size, want)
}

// scanJSONFields finds the wanted fields as text, in a body that is cut off or
// is not JSON. Such a body names no session.
func scanJSONFields(data []byte, size int64, want bodyField) bodyInspection {
	found := bodyInspection{known: want | bodyID | bodySize, size: size}
	if want&bodyModel != 0 {
		found.model = scanJSONModelField(data)
	}
	if want&bodyServiceTier != 0 {
		found.serviceTier = scanJSONServiceTier(data)
	}
	return found
}

func scanJSONModelField(body []byte) string {
	match := jsonModelFieldPattern.FindSubmatch(body)
	if len(match) != 2 {
		return ""
	}
	unquoted, err := strconv.Unquote(`"` + string(match[1]) + `"`)
	if err != nil {
		return ""
	}
	return NormalizeModel(unquoted)
}

// walkJSONFields reads a JSON document from its start until it has the wanted
// fields, or to its end. It does not check the document: ok is false only when
// the walk itself meets something that is not JSON, and what lies past the last
// wanted field is never looked at.
//
// For the session id, an object's own non-blank string session_id,
// conversation_id or thread_id (keys matched case-insensitively) wins over
// anything nested in it; otherwise the first nested match wins. For the model,
// an object's own "model" string decides the answer for that object, even when
// blank; otherwise the first nested match wins. The service tier is the
// document's own and never a nested one. Of a repeated key the first counts.
func walkJSONFields(data []byte, want bodyField) (found bodyInspection, ok bool) {
	walker := jsonFieldWalker{data: data, want: want &^ bodySize}
	id, model := walker.value()
	if !walker.stopped {
		walker.skipSpace()
		if walker.malformed || walker.pos != len(data) {
			return bodyInspection{}, false
		}
		walker.decided = everyBodyField &^ bodySize
	}
	return bodyInspection{known: walker.decided, id: id, model: model, serviceTier: walker.serviceTier}, true
}

// maxJSONDepth is encoding/json's own limit. The walk recurses, so a body of
// nothing but brackets would otherwise overflow the stack.
const maxJSONDepth = 10000

type jsonFieldWalker struct {
	data  []byte
	pos   int
	depth int
	want  bodyField
	// decided is the fields the document's own keys have settled so far.
	decided     bodyField
	serviceTier string
	stopped     bool // everything wanted is decided
	malformed   bool
}

func (w *jsonFieldWalker) skipSpace() {
	for w.pos < len(w.data) {
		switch w.data[w.pos] {
		case ' ', '\t', '\n', '\r':
			w.pos++
		default:
			return
		}
	}
}

func (w *jsonFieldWalker) at(c byte) bool {
	return w.pos < len(w.data) && w.data[w.pos] == c
}

// take steps over c, or finds the document malformed.
func (w *jsonFieldWalker) take(c byte) {
	if !w.at(c) {
		w.malformed = true
		return
	}
	w.pos++
}

func (w *jsonFieldWalker) value() (id, model string) {
	w.skipSpace()
	if w.pos == len(w.data) {
		w.malformed = true
		return "", ""
	}
	switch w.data[w.pos] {
	case '{', '[':
		if w.depth++; w.depth > maxJSONDepth {
			w.malformed = true
			return "", ""
		}
		if w.data[w.pos] == '{' {
			id, model = w.object()
		} else {
			id, model = w.array()
		}
		w.depth--
	case '"':
		w.stringToken()
	case 't':
		w.literal("true")
	case 'f':
		w.literal("false")
	case 'n':
		w.literal("null")
	default:
		w.number()
	}
	return id, model
}

func (w *jsonFieldWalker) literal(word string) {
	if !bytes.HasPrefix(w.data[w.pos:], []byte(word)) {
		w.malformed = true
		return
	}
	w.pos += len(word)
}

func (w *jsonFieldWalker) number() {
	start := w.pos
	for w.pos < len(w.data) {
		switch c := w.data[w.pos]; {
		case c >= '0' && c <= '9', c == '-', c == '+', c == '.', c == 'e', c == 'E':
			w.pos++
			continue
		}
		break
	}
	if w.pos == start {
		w.malformed = true
	}
}

func (w *jsonFieldWalker) array() (id, model string) {
	w.take('[')
	w.skipSpace()
	if w.at(']') {
		w.pos++
		return "", ""
	}
	for {
		childID, childModel := w.value()
		if w.malformed {
			return "", ""
		}
		id, model = cmp.Or(id, childID), cmp.Or(model, childModel)
		w.skipSpace()
		if !w.at(',') {
			w.take(']')
			return id, model
		}
		w.pos++
	}
}

func (w *jsonFieldWalker) object() (id, model string) {
	w.take('{')
	w.skipSpace()
	if w.at('}') {
		w.pos++
		return "", ""
	}
	var nestedID, nestedModel string
	ownModel := false
	for {
		w.skipSpace()
		rawKey := w.stringToken()
		w.skipSpace()
		w.take(':')
		w.skipSpace()
		if w.malformed {
			return "", ""
		}
		if w.at('"') {
			value := w.stringToken()
			if w.malformed {
				return "", ""
			}
			switch classifyJSONKey(rawKey) {
			case bodyModel:
				if !ownModel {
					model, ownModel = NormalizeModel(unquoteJSONString(value)), true
					w.decide(bodyModel)
				}
			case bodyID:
				if id == "" {
					if id = strings.TrimSpace(unquoteJSONString(value)); id != "" {
						w.decide(bodyID)
					}
				}
			case bodyServiceTier:
				if w.depth == 1 && w.decided&bodyServiceTier == 0 {
					w.serviceTier = normalizeServiceTier(unquoteJSONString(value))
					w.decide(bodyServiceTier)
				}
			}
			if w.stopped {
				return id, model
			}
		} else {
			childID, childModel := w.value()
			if w.malformed {
				return "", ""
			}
			nestedID, nestedModel = cmp.Or(nestedID, childID), cmp.Or(nestedModel, childModel)
		}
		w.skipSpace()
		if !w.at(',') {
			w.take('}')
			break
		}
		w.pos++
	}
	if !ownModel {
		model = nestedModel
	}
	return cmp.Or(id, nestedID), model
}

// decide notes that the document's own key settled field, and stops the walk
// when nothing more is wanted. A nested key settles nothing: the document's
// own may still follow.
func (w *jsonFieldWalker) decide(field bodyField) {
	if w.depth != 1 {
		return
	}
	w.decided |= field
	w.stopped = w.want&^w.decided == 0
}

// stringToken returns the raw string token at pos, quotes included.
func (w *jsonFieldWalker) stringToken() []byte {
	start := w.pos
	w.take('"')
	for !w.malformed {
		length := bytes.IndexByte(w.data[w.pos:], '"')
		if length < 0 {
			w.malformed = true
			break
		}
		end := w.pos + length
		w.pos = end + 1
		backslashes := 0
		for index := end - 1; index > start && w.data[index] == '\\'; index-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			return w.data[start:w.pos]
		}
	}
	return nil
}

// classifyJSONKey says which field, if any, a raw object key names. Plain ASCII
// keys, which is nearly all of them, are compared without allocating.
func classifyJSONKey(raw []byte) bodyField {
	content := raw[1 : len(raw)-1]
	for _, c := range content {
		if c == '\\' || c >= utf8.RuneSelf {
			content = []byte(unquoteJSONString(raw))
			break
		}
	}
	switch string(content) {
	case "model":
		return bodyModel
	case "service_tier":
		return bodyServiceTier
	}
	// Every candidate ends in d, and İ, the one longer letter that folds into
	// them, is a byte more than i.
	if n := len(content); n >= len("thread_id") && n <= len("conversation_id")+2 && content[n-1]|0x20 == 'd' {
		if _, ok := jsonCandidates[strings.ToLower(string(content))]; ok {
			return bodyID
		}
	}
	return 0
}

func unquoteJSONString(raw []byte) string {
	content := raw[1 : len(raw)-1]
	if bytes.IndexByte(content, '\\') < 0 && utf8.Valid(content) {
		return string(content)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}
