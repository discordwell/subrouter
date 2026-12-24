package proxy

import (
	"context"
	"fmt"
	"io"
	"testing"
)

// Whose doing a cut stream was, for the log and the counters: only "proxy", a
// read that ended while the client was still there, is a fault of ours.
func TestStreamCancelAttribution(t *testing.T) {
	gone, leave := context.WithCancel(context.Background())
	leave()
	for _, test := range []struct {
		want   string
		client context.Context
		err    error
	}{
		{"upstream", context.Background(), io.ErrUnexpectedEOF},
		{"client", gone, context.Canceled},
		{"proxy", context.Background(), fmt.Errorf("reading body: %w", context.Canceled)},
	} {
		if got, _ := streamCancelAttribution(test.client, test.err); got != test.want {
			t.Errorf("%v with the client %v: canceled_by = %q, want %q", test.err, test.client.Err(), got, test.want)
		}
	}
}
