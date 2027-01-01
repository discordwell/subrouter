package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/discordwell/subrouter/internal/agentrun"
	"github.com/discordwell/subrouter/internal/fsutil"
)

// imagePatience is how long a picture may take. One took 25 s (2027-01-01).
const imagePatience = 5 * time.Minute

// imageKinds is what the end of a file's name says of a picture, in the words of Go's image package.
var imageKinds = map[string]string{".png": "png", ".jpg": "jpeg", ".jpeg": "jpeg"}

// image has Google's own program make a picture (docs/design/google.md) and puts it where the person wants it.
func (r srRunner) image(ctx context.Context, args []string) error {
	flags := optionsOf("image")
	to := flags.String("o", "", "")
	typed, err := parseFlagsAnywhere(flags, args)
	if err != nil {
		return askedWrongly(err)
	}
	words := strings.TrimSpace(strings.Join(typed, " "))
	if words == "" {
		return askedWrongly(r.usageError("image"))
	}
	if *to != "" { // all that can be wrong with it is said before the picture is made
		if imageKinds[strings.ToLower(filepath.Ext(*to))] == "" {
			return askedWrongly(fmt.Errorf("%s has to end in .png or .jpg", *to))
		}
		if folder, err := os.Stat(filepath.Dir(*to)); err != nil || !folder.IsDir() {
			return askedWrongly(fmt.Errorf("there is no folder %s", filepath.Dir(*to)))
		}
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, imagePatience)
	defer cancel()
	if isTerminalWriter(r.errOut) {
		fmt.Fprintln(r.errOut, "Google's program makes the picture. That takes about half a minute.")
	}
	began := time.Now()
	made, err := agentrun.Picture(ctx, words)
	var refusal *agentrun.Refusal
	if errors.As(err, &refusal) {
		if refusal.Fix != "" {
			err = fmt.Errorf("%w. What mends it: %s", err, refusal.Fix)
		}
		return codedFailure{err, refusal.Code}
	}
	if err != nil {
		return err
	}
	if *to == "" {
		*to = freeName(words, strings.ToLower(filepath.Ext(made)))
	}
	size, err := savePicture(made, *to)
	if err != nil {
		return fmt.Errorf("the picture is made and lies at %s: %w", made, err)
	}
	fmt.Fprintf(r.out, "%s, %d x %d, %.0f s\n", *to, size.X, size.Y, time.Since(began).Seconds())
	return nil
}

// savePicture writes a picture to another file, as the kind that its name says.
func savePicture(from, to string) (size image.Point, err error) {
	body, err := os.ReadFile(from)
	if err != nil {
		return size, err
	}
	as, is, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		return size, err
	}
	if want := imageKinds[strings.ToLower(filepath.Ext(to))]; want != is {
		picture, _, err := image.Decode(bytes.NewReader(body))
		if err != nil {
			return size, err
		}
		plain := image.NewRGBA(picture.Bounds()) // or a png of a jpg has 16 bits a colour and is twice as big
		draw.Draw(plain, plain.Bounds(), picture, picture.Bounds().Min, draw.Src)
		var other bytes.Buffer
		if want == "png" {
			err = png.Encode(&other, plain)
		} else {
			err = jpeg.Encode(&other, plain, &jpeg.Options{Quality: 95})
		}
		if err != nil {
			return size, err
		}
		body = other.Bytes()
	}
	return image.Pt(as.Width, as.Height), fsutil.ReplaceFile(to, body, 0o644)
}

// freeName is a name for a picture of these words that no file in this folder has.
func freeName(words, kind string) string {
	parts := strings.FieldsFunc(strings.ToLower(words), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) })
	name := []rune(strings.Join(parts[:min(6, len(parts))], "-"))
	if name = name[:min(60, len(name))]; len(name) == 0 {
		name = []rune("picture")
	}
	file := string(name) + kind
	for n := 2; ; n++ {
		if _, err := os.Lstat(file); err != nil {
			return file
		}
		file = fmt.Sprintf("%s-%d%s", string(name), n, kind)
	}
}
