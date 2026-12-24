package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// commitSuccessfulFailover moves durable stickiness only after the replacement
// account has accepted the request. Candidate selection is provisional: a
// replay/body failure or another upstream error must leave the prior session
// assignment intact so the next request does not start on an unproven account.
//
// And only when the session was FORCED off its account (owner rule P8,
// PATCHES §31): a window that is spent, a dead credential, a model the account
// cannot serve. A limited-not-spent 429 is transient -- the replacement serves
// this one turn and the session keeps its account -- for every provider whose
// selection policy says so (Claude, and Codex since PATCHES §35). A move that
// was already under way (commitFirstSuccess: selection or refresh left a spent
// pin) commits as before: that session was leaving its old account anyway.
//
// outerMoved: the Codex capacity layer above moved the request off t.account
// before this layer ran. This layer never saw why, so it leaves the pin to
// that layer, which commits its own forced moves and keeps the pin on its
// transient ones (codexOverloadFailoverTransport). Committing here used to
// move the session from t.account whenever the replacement failed over once
// more below, whatever the capacity layer's reason for leaving it.
//
// reason names the move for the log line (upstream #532); it decides nothing.
func (t usageLimitRetryTransport) commitSuccessfulFailover(response *http.Response, attempt int, accountID string, firstLeave accountSwitch, outerMoved bool, reason accountMoveReason) error {
	if (!t.commitFirstSuccess && attempt <= 1) || response == nil || response.StatusCode < 200 || response.StatusCode >= 300 ||
		t.server == nil || t.server.Sessions == nil {
		return nil
	}
	if !t.commitFirstSuccess && outerMoved {
		return nil
	}
	if transientFailoverKeepsPin(t.provider, t.commitFirstSuccess, firstLeave) {
		logTransientFailoverKept(t.logger, t.agent, t.session, t.account, accountID, firstLeave)
		return nil
	}
	expectedAccount := t.expectedAccount
	if expectedAccount == "" {
		expectedAccount = t.account
	}
	if err := t.server.commitSuccessfulHTTPResponseWithReason(response, t.agent, t.session, expectedAccount, accountID, t.userEmail, reason); err != nil {
		return fmt.Errorf("persist successful session reassignment: %w", err)
	}
	return nil
}

func (s Server) commitSuccessfulHTTPResponse(response *http.Response, agentType, sessionID, expectedAccountID, accountID, userEmail string) error {
	return s.commitSuccessfulHTTPResponseWithReason(response, agentType, sessionID, expectedAccountID, accountID, userEmail, "")
}

// commitSuccessfulHTTPResponseWithReason defers durable reassignment until the
// response body proves that the replacement request completed successfully.
func (s Server) commitSuccessfulHTTPResponseWithReason(response *http.Response, agentType, sessionID, expectedAccountID, accountID, userEmail string, reason accountMoveReason) error {
	commit := func() error {
		swapped, err := s.commitSessionReassignment(agentType, sessionID, expectedAccountID, accountID, userEmail)
		if err == nil && swapped {
			s.chose(agentType, sessionID, accountID, "", string(reason))
			if reason != "" && s.Logger != nil {
				s.Logger.Warn("session account move committed after successful response",
					"agent", agentType,
					"session", sessionID,
					"from_account", expectedAccountID,
					"to_account", accountID,
					"move_reason", reason,
				)
			}
		}
		return err
	}
	if response == nil || response.Body == nil || response.Body == http.NoBody {
		return commit()
	}
	// A body that ends without the success its move was waiting for leaves the
	// session where it was, which is correct -- but it used to leave no trace,
	// and a stream whose terminal event could never be read (PATCHES §25)
	// failed every commit for days without one line.
	contentEncoding := response.Header.Get("Content-Encoding")
	missed := func(reason string) {
		if s.Logger != nil {
			s.Logger.Warn("provisional session move not committed",
				"agent", agentType,
				"session", sessionID,
				"from_account", expectedAccountID,
				"to_account", accountID,
				"reason", reason,
				"content_encoding", contentEncoding)
		}
	}
	if strings.HasPrefix(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
		// A streaming API has only accepted the request when its terminal event
		// says the turn completed. HTTP 200 headers alone are not enough: Codex
		// and Anthropic-shaped providers can end a 200 stream with a failure.
		response.Body = newSessionCommitSSEReadCloser(response.Body, commit, missed)
		return nil
	}
	// A non-streaming 2xx can still reset or truncate while its body is copied
	// to the client. Commit only on clean EOF so such a response does not pin
	// the session to the account that failed it.
	response.Body = newSessionCommitEOFReadCloser(response.Body, commit, missed)
	return nil
}

type sessionCommitEOFReadCloser struct {
	reader   io.Reader
	closer   io.Closer
	commit   func() error
	missed   func(reason string)
	finished bool
}

// missed, when set, is told once why the body ended without committing.
func newSessionCommitEOFReadCloser(body io.ReadCloser, commit func() error, missed func(reason string)) io.ReadCloser {
	return &sessionCommitEOFReadCloser{reader: body, closer: body, commit: commit, missed: missed}
}

func (r *sessionCommitEOFReadCloser) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if r.finished {
		return n, err
	}
	if err == io.EOF {
		r.finished = true
		if r.commit != nil {
			if commitErr := r.commit(); commitErr != nil {
				return n, fmt.Errorf("persist successful response session reassignment: %w", commitErr)
			}
		}
	}
	return n, err
}

func (r *sessionCommitEOFReadCloser) Close() error {
	if !r.finished {
		r.finished = true
		if r.missed != nil {
			r.missed("body closed before EOF")
		}
	}
	return r.closer.Close()
}

const sessionCommitSSEMaxLineBytes = 1 << 20

type sessionCommitSSEReadCloser struct {
	io.ReadCloser
	commit       func() error
	missed       func(reason string)
	line         []byte
	eventName    string
	eventData    []byte
	discardEvent bool
	terminal     bool
}

// missed, when set, is told once why the stream ended without committing.
func newSessionCommitSSEReadCloser(body io.ReadCloser, commit func() error, missed func(reason string)) io.ReadCloser {
	return &sessionCommitSSEReadCloser{ReadCloser: body, commit: commit, missed: missed}
}

// miss ends the observation without a commit and says why, once.
func (r *sessionCommitSSEReadCloser) miss(reason string) {
	if r.terminal {
		return
	}
	r.terminal = true
	if r.missed != nil {
		r.missed(reason)
	}
}

func (r *sessionCommitSSEReadCloser) Read(p []byte) (int, error) {
	n, readErr := r.ReadCloser.Read(p)
	if n > 0 && !r.terminal {
		terminal, success := r.observe(p[:n], false)
		if terminal && !success {
			r.miss("stream reported failure")
		} else if terminal {
			r.terminal = true
			if r.commit != nil {
				if err := r.commit(); err != nil {
					// Do not deliver the terminal-success bytes after failing to
					// persist their routing consequence. Earlier streamed content
					// may already be visible, but the client sees a broken stream,
					// not a falsely completed turn.
					return 0, fmt.Errorf("persist successful streamed session reassignment: %w", err)
				}
			}
		}
	}
	if readErr == io.EOF && !r.terminal {
		terminal, success := r.observe(nil, true)
		if terminal && !success {
			r.miss("stream reported failure")
		} else if terminal {
			r.terminal = true
			if r.commit != nil {
				if err := r.commit(); err != nil {
					return n, fmt.Errorf("persist successful streamed session reassignment: %w", err)
				}
			}
		} else {
			r.miss("stream ended without a terminal event")
		}
	}
	return n, readErr
}

func (r *sessionCommitSSEReadCloser) Close() error {
	r.miss("stream closed before its terminal event")
	return r.ReadCloser.Close()
}

func (r *sessionCommitSSEReadCloser) observe(chunk []byte, _ bool) (bool, bool) {
	for _, b := range chunk {
		if b != '\n' {
			if len(r.line) < sessionCommitSSEMaxLineBytes {
				r.line = append(r.line, b)
			} else {
				r.discardEvent = true
			}
			continue
		}
		if terminal, success := r.finishLine(); terminal {
			return terminal, success
		}
	}
	// EOF is deliberately not a success signal. A cleanly closed HTTP body can
	// still be a provider-side truncation, and committing a provisional account
	// on that ambiguity would pin the session to an account that never completed
	// the turn. Only a recognized terminal success event may commit.
	return false, false
}

func (r *sessionCommitSSEReadCloser) finishLine() (bool, bool) {
	line := bytes.TrimSuffix(r.line, []byte{'\r'})
	r.line = r.line[:0]
	if len(line) == 0 {
		return r.finishEvent()
	}
	if r.discardEvent {
		return false, false
	}
	if bytes.HasPrefix(line, []byte("event:")) {
		r.eventName = strings.ToLower(strings.TrimSpace(string(bytes.TrimPrefix(line, []byte("event:")))))
		return false, false
	}
	if !bytes.HasPrefix(line, []byte("data:")) {
		return false, false
	}
	data := bytes.TrimPrefix(line, []byte("data:"))
	data = bytes.TrimPrefix(data, []byte{' '})
	if len(r.eventData) > 0 {
		r.eventData = append(r.eventData, '\n')
	}
	if len(r.eventData)+len(data) > sessionCommitSSEMaxLineBytes {
		r.discardEvent = true
		r.eventData = r.eventData[:0]
		return false, false
	}
	r.eventData = append(r.eventData, data...)
	return false, false
}

func (r *sessionCommitSSEReadCloser) finishEvent() (bool, bool) {
	if r.discardEvent {
		r.discardEvent = false
		r.eventData = r.eventData[:0]
		r.eventName = ""
		return false, false
	}
	payload := bytes.TrimSpace(r.eventData)
	r.eventData = r.eventData[:0]
	eventName := r.eventName
	r.eventName = ""
	if bytes.Equal(payload, []byte("[DONE]")) {
		return true, true
	}
	var event map[string]any
	if len(payload) > 0 && json.Unmarshal(payload, &event) == nil {
		if payloadType := strings.ToLower(strings.TrimSpace(stringField(event, "type"))); payloadType != "" {
			eventName = payloadType
		}
	}
	switch eventName {
	case "response.completed", "response.done", "message_stop", "done":
		return true, true
	case "response.failed", "response.incomplete", "error":
		return true, false
	default:
		return false, false
	}
}

func (s Server) commitSessionReassignment(agentType, sessionID, expectedAccountID, accountID, userEmail string) (bool, error) {
	if s.Sessions == nil {
		return true, nil
	}
	current, swapped, err := s.Sessions.CompareAndPut(agentType, sessionID, expectedAccountID, accountID, userEmail)
	if err != nil {
		return false, err
	}
	if s.Logger != nil && !swapped {
		// Correct -- another writer moved the session first, and the newer
		// assignment wins -- but a refused commit used to be invisible.
		s.Logger.Warn("provisional session move not committed",
			"agent", agentType,
			"session", sessionID,
			"from_account", expectedAccountID,
			"to_account", accountID,
			"reason", "pin changed",
			"pinned_account", current.AccountID)
	} else if s.Logger != nil && expectedAccountID != accountID {
		// Selection skips logAccountMove for a provisional move (nothing has
		// moved yet), so this is the line that records it once it has.
		s.Logger.Warn("session moved to another account; upstream prompt cache is cold",
			"agent", agentType,
			"session", sessionID,
			"from_account", expectedAccountID,
			"to_account", accountID,
			"committed_after_success", true)
	}
	return swapped, nil
}
