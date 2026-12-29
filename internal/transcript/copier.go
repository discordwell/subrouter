package transcript

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultCopyTimeout = 30 * time.Minute
	// copyQuietPeriod keeps a file that is being written out of a pass.
	copyQuietPeriod = 2 * time.Minute
	// copyStartBytes is how much of a file tells it from another of its name. The first line holds the time to the nanosecond.
	copyStartBytes = 4096
)

// Cloud is a place that a Copier brings plain files to.
type Cloud interface {
	// Destination is its address, for the log.
	Destination() string
	// size is how long the object is, 0 when there is none, and below 0 for one that cannot be gone on with.
	size(ctx context.Context, name string) (int64, error)
	// start is the first n bytes of an object.
	start(ctx context.Context, name string, n int64) ([]byte, error)
	// extend makes an object that holds the first have bytes of file hold the first size.
	extend(ctx context.Context, name string, file *os.File, have, size int64) error
	// forget deletes every object whose name begins so.
	forget(ctx context.Context, prefix string) error
}

// CopierConfig says which folder goes where, and how much of it stays.
type CopierConfig struct {
	Dir      string
	Clouds   []Cloud
	Interval time.Duration
	// Timeout ends one pass. The next goes on where it stopped.
	Timeout time.Duration
	// Retention and MaxBytes delete files here, by age and by the size of the folder. 0 is no such limit.
	Retention time.Duration
	MaxBytes  int64
	Logger    *slog.Logger
	Now       func() time.Time
}

// Copier brings the plain files of a folder to one cloud or several, and keeps the folder small. A file goes here only once each
// cloud has all of it, and no file is ever written over another in a cloud.
type Copier struct {
	CopierConfig
	copied map[string]localFile // by path, as each cloud has it
	// upMu is held while a file goes up, so that none of a folder that is forgotten goes up after that.
	upMu sync.Mutex
}

// NewCopier returns nil, which does nothing, when there is no folder or no cloud.
func NewCopier(config CopierConfig) *Copier {
	if config.Dir = strings.TrimSpace(config.Dir); config.Dir == "" || len(config.Clouds) == 0 {
		return nil
	}
	if config.Timeout <= 0 {
		config.Timeout = defaultCopyTimeout
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	return &Copier{CopierConfig: config, copied: map[string]localFile{}}
}

// Run makes a pass at once and then every interval.
func (c *Copier) Run(ctx context.Context) {
	if c == nil || c.Interval <= 0 {
		return
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if err := c.SyncOnce(ctx); err != nil {
				c.Logger.Warn("transcripts are not all copied; the next pass goes on with them", "error", err)
			}
			timer.Reset(c.Interval)
		}
	}
}

// Forget deletes the copies of a folder, given relative to Dir, that is gone here.
func (c *Copier) Forget(ctx context.Context, folder string) error {
	if c == nil {
		return nil
	}
	c.upMu.Lock()
	defer c.upMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	var errs []error
	for _, cloud := range c.Clouds {
		if err := cloud.forget(ctx, strings.Trim(filepath.ToSlash(folder), "/")+"/"); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cloud.Destination(), err))
		}
	}
	return errors.Join(errs...)
}

// SyncOnce makes one pass. A file that cannot be copied keeps no other from it, and is tried again by the next.
func (c *Copier) SyncOnce(ctx context.Context) error {
	pass, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	// Room is made before as well as after, since a long queue can take the whole pass.
	first := c.prune(pass)
	files, _, err := collectTranscriptFiles(c.Dir)
	if err != nil {
		return err
	}
	for _, file := range files {
		if file.size == 0 || c.Now().Sub(file.modTime) < copyQuietPeriod || c.copied[file.path] == file {
			continue
		}
		err := c.copy(pass, file)
		if err == nil {
			c.copied[file.path] = file
			continue
		}
		if pass.Err() != nil {
			if ctx.Err() == nil { // the usual end of a pass with a long queue
				c.Logger.Info("a pass of the transcripts used up its time; the next goes on", "stopped_at", file.relPath)
				return first
			}
			return ctx.Err()
		}
		c.Logger.Warn("a transcript was not copied", "file", file.relPath, "error", err)
		first = errors.Join(first, err)
	}
	return errors.Join(first, c.prune(pass))
}

func (c *Copier) copy(ctx context.Context, file localFile) error {
	c.upMu.Lock()
	defer c.upMu.Unlock()
	if _, err := os.Stat(file.path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var errs []error
	for _, cloud := range c.Clouds {
		errs = append(errs, func() error {
			name, have, err := find(ctx, cloud, file)
			if err != nil || have == file.size {
				return err
			}
			opened, err := os.Open(file.path)
			if err != nil {
				return err
			}
			defer opened.Close()
			return cloud.extend(ctx, name, opened, have, file.size)
		}())
	}
	return errors.Join(errs...)
}

// find is under which name a cloud holds file, and how much of it. A chat that goes on after its file was deleted here begins a
// new file of the same name. What the cloud has by then is no beginning of that one, which so gets a name with a mark of its
// first line.
func find(ctx context.Context, cloud Cloud, file localFile) (name string, have int64, err error) {
	own, err := startOf(file.path)
	if err != nil {
		return "", 0, err
	}
	first, _, _ := bytes.Cut(own, []byte("\n"))
	mark := sha256.Sum256(first)
	for _, name := range []string{file.relPath, strings.TrimSuffix(file.relPath, ".jsonl") + "." + hex.EncodeToString(mark[:6]) + ".jsonl"} {
		have, err := cloud.size(ctx, name)
		if err != nil || have == 0 {
			return name, 0, err
		}
		if have > 0 && have <= file.size {
			there, err := cloud.start(ctx, name, min(have, copyStartBytes))
			if err != nil {
				return "", 0, err
			}
			if len(there) > 0 && bytes.HasPrefix(own, there) {
				return name, have, nil
			}
		}
	}
	return "", 0, fmt.Errorf("%s holds something else under both names of %s; the file stays here", cloud.Destination(), file.relPath)
}

func startOf(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, copyStartBytes))
}

// prune deletes the oldest files that Retention and MaxBytes let go.
func (c *Copier) prune(ctx context.Context) error {
	if c.Retention <= 0 && c.MaxBytes <= 0 {
		return nil
	}
	files, total, err := collectTranscriptFiles(c.Dir)
	if err != nil {
		return err
	}
	for _, file := range files {
		old := c.Retention > 0 && c.Now().Sub(file.modTime) >= c.Retention
		if !old && (c.MaxBytes <= 0 || total <= c.MaxBytes) {
			break
		}
		gone, one := c.retire(ctx, file)
		if gone {
			total -= file.size
			delete(c.copied, file.path)
		}
		err = errors.Join(err, one)
	}
	pruneEmptyDirs(c.Dir)
	return err
}

// retire deletes file if every cloud has all of it.
func (c *Copier) retire(ctx context.Context, file localFile) (gone bool, err error) {
	for _, cloud := range c.Clouds {
		if _, have, err := find(ctx, cloud, file); err != nil || have != file.size {
			return false, err
		}
	}
	now, err := os.Stat(file.path)
	if err != nil || now.Size() != file.size || !now.ModTime().Equal(file.modTime) { // written to meanwhile
		return false, nil
	}
	return true, os.Remove(file.path)
}

type localFile struct {
	path    string
	relPath string
	size    int64
	modTime time.Time
}

// collectTranscriptFiles is the files of a folder, oldest first, and their size together.
func collectTranscriptFiles(dir string) (files []localFile, total int64, err error) {
	err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if errors.Is(walkErr, os.ErrNotExist) { // nothing was recorded yet, or it went while we looked
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files = append(files, localFile{path: path, relPath: filepath.ToSlash(relPath), size: info.Size(), modTime: info.ModTime()})
		total += info.Size()
		return nil
	})
	sort.Slice(files, func(i, j int) bool {
		if files[i].modTime.Equal(files[j].modTime) {
			return files[i].path < files[j].path
		}
		return files[i].modTime.Before(files[j].modTime)
	})
	return files, total, err
}

func pruneEmptyDirs(root string) {
	var dirs []string
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && entry.IsDir() && path != root {
			dirs = append(dirs, path)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- { // the deepest first
		_ = os.Remove(dirs[i])
	}
}
