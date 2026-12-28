package fsutil

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// maxLine is far longer than any line that a daemon writes into a file of records, so a longer one is damage.
const maxLine = 64 << 10

// Lines is values as a file of JSON lines, without one that does not encode.
func Lines[T any](values []T) []byte {
	var body bytes.Buffer
	for _, value := range values {
		if raw, err := json.Marshal(value); err == nil {
			body.Write(append(raw, '\n'))
		}
	}
	return body.Bytes()
}

// AppendLines adds values to the file of JSON lines at path, which it makes with its folder where there is none, and says
// how long the file is then. It is one write: a worker that retires and the one in its place add to the same file, and
// O_APPEND keeps whole writes from mixing.
func AppendLines[T any](path string, values []T) (size int64, err error) {
	if len(values) == 0 {
		return 0, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return 0, err
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	if _, err := file.Write(Lines(values)); err != nil {
		_ = file.Close()
		return 0, err
	}
	info, statErr := file.Stat()
	if err := errors.Join(statErr, file.Close()); err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// ReadLines hands each line of the file at path to take. A line that does not decode, or is longer than any that is
// written, is damage and left out: to end there instead would lose all that follows it.
func ReadLines[T any](path string, take func(T)) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, maxLine)
	for {
		raw, err := reader.ReadSlice('\n')
		overlong := errors.Is(err, bufio.ErrBufferFull)
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = reader.ReadSlice('\n')
		}
		var value T
		if !overlong && json.Unmarshal(raw, &value) == nil {
			take(value)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
