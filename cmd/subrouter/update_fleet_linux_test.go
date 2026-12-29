package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// terminal is one with nobody at it: what a program writes there, and what is typed.
type terminal struct {
	hand, screen *os.File
	seen         lockedBuffer
}

func openTerminal(t *testing.T) *terminal {
	t.Helper()
	hand, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no terminal here: %v", err)
	}
	number, err := unix.IoctlGetInt(int(hand.Fd()), unix.TIOCGPTN)
	if err == nil {
		err = unix.IoctlSetPointerInt(int(hand.Fd()), unix.TIOCSPTLCK, 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	screen, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	at := &terminal{hand: hand, screen: screen}
	go func() {
		piece := make([]byte, 4096)
		for {
			n, err := hand.Read(piece)
			_, _ = at.seen.Write([]byte(strings.ReplaceAll(string(piece[:n]), "\r", "")))
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { _, _ = screen.Close(), hand.Close() })
	return at
}

// The owner, 2026-12-29: "okay so if there's like one bricked machine then we should get a warning not a hard no, and it keeps retrying
// until you answer."
func TestOneBrickedMachineKeepsNobody(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: real updates on three machines")
	}
	t.Parallel()
	bin := t.TempDir()
	machines := threeMachines(t, "")
	asFleet(t, bin, machines)
	here, silent := machines["here"], filepath.Join(bin, "two.silent")
	const back, forth = "subrouter v9.9.1, subrouter.previous v9.9.2", "subrouter v9.9.2, subrouter.previous v9.9.1"
	are := func(when string, one, two, this string) {
		t.Helper()
		for name, builds := range map[string]string{"one": one, "two": two, "here": this} {
			t.Log(when, name)
			machines[name].has(t, builds)
		}
	}
	// goes types the command, and answers its question once that stands there.
	goes := func(good bool, words []string, answer func(at *terminal)) string {
		t.Helper()
		at := openTerminal(t)
		command := here.command(append([]string{"update", "--everywhere"}, words...)...)
		command.Env = append(command.Env, "PATH="+bin+":"+os.Getenv("PATH"))
		command.Stdin, command.Stdout, command.Stderr = at.screen, at.screen, at.screen
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(time.Minute); !strings.Contains(at.seen.String(), " the others Y/N?"); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("it asks nobody: %s", at.seen.String())
			}
		}
		answer(at)
		err := command.Wait()
		time.Sleep(100 * time.Millisecond) // its last words are on their way
		if said := at.seen.String(); (err == nil) != good {
			t.Fatalf("it ended with %v: %s", err, said)
		}
		return at.seen.String()
	}
	types := func(words string) func(*terminal) {
		return func(at *terminal) { _, _ = at.hand.WriteString(words + "\n") }
	}
	previous := []string{"previous"}

	putFile(t, silent, "")
	said := goes(false, previous, types("n"))
	if !strings.Contains(said, "\nCan't reach two\nRoll back the others Y/N? ") || !strings.Contains(said, "nothing was changed on any machine") {
		t.Errorf("the question is %q", said)
	}
	are("after a no,", forth, forth, forth)

	// The box is back before anybody has said a word.
	said = goes(true, previous, func(*terminal) {
		if err := os.Remove(silent); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(said, "\nAll of them answer now, so all go together\n") {
		t.Errorf("the question goes away without a word: %q", said)
	}
	are("once it answered,", back, back, back)

	putFile(t, silent, "")
	said = goes(true, previous, types("perhaps\nY"))
	if strings.Count(said, "Roll back the others Y/N?") < 2 || !regexp.MustCompile(`two was not reached\. It was on v9\.9\.1 when last seen, [A-Z][a-z]{2} \d+ \d\d:\d\d\. Once it can: sr update --on two v9\.9\.2\n`).MatchString(said) {
		t.Errorf("it does not say what became of the box: %q", said)
	}
	are("after a yes,", forth, back, forth)
}
