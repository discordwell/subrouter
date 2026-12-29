package providers

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Answer is a provider's answer before anything of it has reached the client.
type Answer struct {
	Status int
	Header http.Header
	Body   []byte // its start, where the status is an error
	Now    time.Time
}

// Reading is what the router needs to know of an answer. It never holds the provider's words.
type Reading struct {
	Says  Says
	Until time.Time // when that is over, zero where the provider named no time
}

// Says is what an answer means for the account that it was given to.
type Says int

const (
	Answered   Says = iota
	Spent           // no plan or money left
	LoginEnded      // this key or login opens nothing until there is a new one
	WrongModel      // the account may not use the model
	Burst           // too many at once, for a moment
	Overloaded      // no room, whoever asks
	Failed          // the provider's own trouble
	Yours           // the request's own fault
)

// Common reads what most providers say. They share no status for a key without money: it is 402 at
// OpenRouter, Together and DeepSeek, 403 at OpenRouter where the key has a limit of its own, 412 at
// Fireworks, 401 at OpenCode Zen and 429 at Qwen. All but 402 have other meanings too, so there the
// words count.
func Common(a Answer) Reading {
	r, _, _ := common(a)
	return r
}

func common(a Answer) (r Reading, code, words string) {
	r.Until = retryAfter(a.Header, a.Now)
	if a.Status < 400 {
		return r, "", ""
	}
	code, words = errorOf(a.Body)
	soon := !r.Until.IsZero() && r.Until.Sub(a.Now) < time.Minute
	switch s := a.Status; {
	case s == 402,
		slices.Contains([]int{401, 403, 412, 429}, s) && !(s == 429 && soon) && has(words, "quota", "credit", "insufficient balance", "usage limit", "usage_limit",
			"spending limit", "budget limit", "key limit", "monthly limit", "suspended"):
		r.Says = Spent
	case s == 401,
		(s == 400 || s == 403) && has(words, "authentication_error", "unauthorized", "invalid_token", "invalid_api_key", "token_expired", "invalid_grant",
			"invalid authentication", "invalid access token", "token has expired", "invalid api key", "invalid api-key", "incorrect api key"):
		r.Says = LoginEnded
	case s == 429:
		r.Says = Burst
	case s == 529:
		r.Says = Overloaded
	case s >= 500:
		r.Says = Failed
	default:
		r.Says = Yours
	}
	return r, code, words
}

func has(words string, any ...string) bool {
	return slices.ContainsFunc(any, func(w string) bool { return strings.Contains(words, w) })
}

// errorOf is the code of an error, and its type, code and message in one string in small letters. The
// error is an object, a string, or the body itself.
func errorOf(body []byte) (code, words string) {
	var all []string
	var list []json.RawMessage // Google puts the error into one
	if json.Unmarshal(body, &list) == nil && len(list) > 0 {
		body = list[0]
	}
	for raw := json.RawMessage(body); raw != nil; {
		var said struct {
			Type, Message string
			Code          any
			Error         json.RawMessage
		}
		var plain string
		if json.Unmarshal(raw, &plain) == nil {
			all = append(all, plain)
			break
		}
		if json.Unmarshal(raw, &said) != nil {
			break
		}
		if text, ok := said.Code.(string); ok {
			code = text
		}
		all = append(all, said.Type, code, said.Message)
		raw = said.Error
	}
	return code, strings.ToLower(strings.Join(strings.Fields(strings.Join(all, " ")), " "))
}

// retryAfter reads both forms of the header, and believes no time more than eight days off.
func retryAfter(h http.Header, now time.Time) (until time.Time) {
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if seconds, err := strconv.Atoi(raw); err == nil {
		until = now.Add(time.Duration(min(seconds, 8*24*3600)) * time.Second)
	} else if at, err := http.ParseTime(raw); err == nil {
		until = at
	}
	if most := now.Add(8 * 24 * time.Hour); until.After(most) {
		return most
	}
	if !until.After(now) {
		return time.Time{}
	}
	return until
}
