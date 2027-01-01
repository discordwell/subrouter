//go:build !windows

package main

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Google's program says a remark and some path, keeps each try beside other files of its own, and always makes a jpg. So the picture is
// the last one in the folder of this conversation and not what the model says, and it goes where the person said, as what its name says.
// On a limit that is used up nothing is begun. The made-up agy does as the real one did on 2027-01-01.
func TestAPictureGoesWhereThePersonSaid(t *testing.T) {
	s := newStranger(t)
	picture := func(width, height int) string {
		var body bytes.Buffer
		if err := jpeg.Encode(&body, image.NewGray(image.Rect(0, 0, width, height)), nil); err != nil {
			t.Fatal(err)
		}
		return body.String()
	}
	s.put(t, "first.jpg", picture(8, 8))
	s.put(t, "last.jpg", picture(64, 48))
	s.put(t, "limits", `{"id":"gemini-5h","remaining_fraction":0.5}`)
	program := `#!/bin/sh
case "$1" in
usage) echo "{\"command\":{\"data\":{\"groups\":[{\"buckets\":[$(cat "$HOME/limits")]}]}}}"; exit ;;
login) exit 0 ;;
esac
cat >> "$HOME/briefs"
brain=$HOME/.gemini/antigravity-cli/brain
mkdir -p "$brain/this" "$brain/other"
cp "$HOME/first.jpg" "$brain/this/tank_2.jpg"; touch -t 202601010000 "$brain/this/tank_2.jpg"
cp "$HOME/last.jpg" "$brain/this/tank_1.jpg"; touch -t 202601010001 "$brain/this/tank_1.jpg"
cp "$HOME/first.jpg" "$brain/other/tank_3.jpg"; echo x > "$brain/this/notes.md"
echo '{"event":"init","conversation_id":"this","init":{"model":"gemini-4-hydrogen"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"this","step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"I have started. /some/where/else.jpg\n"}}'
echo '{"event":"result","result":{"conversation_id":"this","status":"SUCCESS","response":"I have started. /some/where/else.jpg\n"}}'
`
	if err := os.WriteFile(filepath.Join(s.bin, "agy"), []byte(program), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ to, kind string }{{"tank.png", "png"}, {"", "jpeg"}, {"", "jpeg"}} {
		words := []string{"image", "A hover tank,", "seen from above"}
		if test.to != "" {
			words = append(words, "-o", test.to)
		}
		said, err := s.sr(words...)
		file, _, _ := strings.Cut(said, ",")
		size, kind, failed := image.DecodeConfig(strings.NewReader(s.file(file)))
		if err != nil || failed != nil || kind != test.kind || size.Width != 64 || size.Height != 48 || test.to != "" && file != test.to || !strings.Contains(said, "64 x 48") {
			t.Errorf("for %q: %v, %v, a %s of %d x %d, and it says\n%s", test.to, err, failed, kind, size.Width, size.Height, said)
		}
	}
	if made, _ := filepath.Glob(filepath.Join(s.home, "a-hover-tank*.jpg")); len(made) != 2 {
		t.Errorf("two pictures of the same words are %q", made)
	}
	if briefs := s.file("briefs"); strings.Count(briefs, "A hover tank, seen from above") != 3 {
		t.Errorf("agy was asked for\n%s", briefs)
	}

	s.put(t, "briefs", "")
	s.put(t, "limits", fmt.Sprintf(`{"id":"gemini-5h","remaining_fraction":0,"reset_time":"%s"}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339)))
	for _, test := range []struct {
		to, says string
		code     int
	}{{"tank.gif", ".png or .jpg", 2}, {"nowhere/tank.png", "nowhere", 2}, {"other.png", "gemini-5h limit is used up until", 75}} {
		said, err := s.sr("image", "a tank", "-o", test.to)
		var ended *exec.ExitError
		if !errors.As(err, &ended) || ended.ExitCode() != test.code || !strings.Contains(said, test.says) || s.file("briefs") != "" {
			t.Errorf("%s: %v\n%s", test.to, err, said)
		}
	}
}
