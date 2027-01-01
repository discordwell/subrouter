//go:build !windows

package main

import (
	"strings"
	"testing"
)

// A terminal says by itself that somebody left its window and came back, and puts signs around what is pasted. On 2027-01-01 somebody left
// it to copy a key, and the three signs of that were saved as the beginning of the key: each request failed, and nothing said why.
func TestWhatATerminalSaysByItselfIsNoPartOfAKey(t *testing.T) {
	s := newStranger(t)
	said := s.atATerminal(t, "\x1b[O\x1b[Iwork\n\x1b[O\x1b[I\x1b[200~made-up-key\x1b[201~\n", "add-key", "--provider", "gemini")
	if kept := s.tree(t); !strings.Contains(kept, `\"made-up-key\"`) || !strings.Contains(kept, `\"gemini:work\"`) {
		t.Errorf("it says\n%s\nand keeps\n%s", said, kept)
	}
}
