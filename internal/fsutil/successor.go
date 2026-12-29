package fsutil

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ErrNoRoom is HoldSuccessor's error.
var ErrNoRoom = errors.New("the login was not renewed, because the new one could not be saved")

// Successor is the place of a login file's next version. It is made before the
// refresh token is spent, since the provider gives each new one out once, and
// the new login is written into it. Its name says which login it follows.
type Successor struct {
	path, held string
	room       int
	kept       bool
}

func successorPath(path, follows string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".after-"+follows[:min(16, len(follows))])
}

// HoldSuccessor shows that the login file at path can be replaced, and keeps
// the room that takes until Release. follows is the version of the login that
// is about to be renewed.
func HoldSuccessor(path, follows string) (*Successor, error) {
	s := &Successor{path: path, held: successorPath(path, follows), room: 64 << 10}
	if now, err := os.Stat(path); err == nil {
		s.room = max(s.room, 2*int(now.Size()))
	}
	room := make([]byte, s.room)
	_, _ = rand.Read(room) // some file systems store zeros in no room at all
	// Nobody takes the room, or a login that is not written to its end, for a
	// login: the deploy scripts look at both ends (settle_logins).
	room[0], room[s.room-1] = 0, 0
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		err = s.fill(os.O_TRUNC, room)
	}
	if err != nil {
		s.Release()
		return nil, fmt.Errorf("%w: %w", ErrNoRoom, WithoutPath(err))
	}
	return s, nil
}

func (s *Successor) fill(how int, body []byte) error {
	file, err := os.OpenFile(s.held, os.O_CREATE|os.O_WRONLY|how, 0o600)
	if err != nil {
		return err
	}
	err = MatchDirOwner(file, filepath.Dir(s.held))
	if err == nil {
		_, err = file.Write(body)
	}
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

// Keep writes body into the held place. From then on it is on the disk, and
// Newest finds it. The rest of the room becomes spaces, which JSON allows: on
// a full APFS disk even a cut to body's length finds no room.
func (s *Successor) Keep(body []byte) error {
	spaces := bytes.Repeat([]byte(" "), max(0, s.room-len(body)))
	if err := s.fill(0, append(bytes.Clone(body), spaces...)); err != nil {
		return WithoutPath(err)
	}
	s.kept = true
	_ = os.Truncate(s.held, int64(len(body)))
	return nil
}

// Place puts what is kept in the file's place. Where that fails the next
// holder of the login's lock does it (FinishReplace).
func (s *Successor) Place() error {
	if err := os.Rename(s.held, s.path); err != nil {
		return WithoutPath(err)
	}
	DropSuccessors(s.path)
	return SyncDir(filepath.Dir(s.path))
}

// Save is Keep and then Place, tried for ten seconds: the login in body is the
// only one that still works.
func (s *Successor) Save(body []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return Until(ctx, func() error {
		if err := s.Keep(body); err != nil {
			return err
		}
		return s.Place()
	})
}

// Release gives the room back. A login that is kept in it stays.
func (s *Successor) Release() {
	if !s.kept {
		_ = os.Remove(s.held)
	}
}

// Until tries again until try succeeds or ctx ends.
func Until(ctx context.Context, try func() error) error {
	for pause := 50 * time.Millisecond; ; pause = min(2*pause, 2*time.Second) {
		err := try()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}

// Newest reads the login file at path, or the next login where that could not
// be put in the file's place and lies beside it. at is where it was. version
// is "" for a body that is no whole login. Everybody who reads such a file
// reads it here: the file alone may hold a spent refresh token.
func Newest(path string, version func(body []byte) string) (body []byte, at string, err error) {
	at = path
	if body, err = os.ReadFile(path); err != nil {
		return nil, at, err
	}
	for follows := version(body); follows != ""; {
		held := successorPath(path, follows)
		next, err := os.ReadFile(held)
		if err != nil || held == at || version(next) == "" {
			break
		}
		body, at, follows = next, held, version(next)
	}
	return body, at, nil
}

// FinishReplace puts that next login in the file's place, for a holder of the
// login's lock, and clears away what follows no login.
func FinishReplace(path string, version func(body []byte) string) error {
	body, at, err := Newest(path, version)
	if err != nil || version(body) == "" {
		return nil // only a whole login says what lies beside it
	}
	if at != path {
		if err := os.Rename(at, path); err != nil {
			return WithoutPath(err)
		}
	}
	DropSuccessors(path)
	return nil
}

// DropSuccessors removes what lies beside a login file that is replaced or
// removed.
func DropSuccessors(path string) {
	left, _ := filepath.Glob(successorPath(path, "*"))
	for _, held := range left {
		_ = os.Remove(held)
	}
}

// WithoutPath drops the path, which may hold digits that read as a status.
func WithoutPath(err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return linkErr.Err
	}
	return err
}
