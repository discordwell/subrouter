package main

import (
	"bytes"
	"strings"
	"sync"
)

// signalingWriter closes seen once the output holds marker.
type signalingWriter struct {
	buf    bytes.Buffer
	marker string
	seen   chan struct{}
	once   sync.Once
}

func (w *signalingWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if strings.Contains(w.buf.String(), w.marker) {
		w.once.Do(func() { close(w.seen) })
	}
	return n, err
}

func withoutLockFiles(tree map[string]string) map[string]string {
	kept := map[string]string{}
	for path, value := range tree {
		if !strings.HasSuffix(path, ".lock") {
			kept[path] = value
		}
	}
	return kept
}
