package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// parentArgs is the command line that started this process's parent.
func parentArgs() ([]string, error) {
	// The number of arguments, the path of the program, NULs, and the arguments with a NUL after each.
	raw, err := unix.SysctlRaw("kern.procargs2", os.Getppid())
	if err != nil {
		return nil, err
	}
	if len(raw) < 4 {
		return nil, errors.New("kern.procargs2 is cut short")
	}
	count, rest := int(binary.NativeEndian.Uint32(raw)), raw[4:]
	_, rest, _ = bytes.Cut(rest, []byte{0})
	args := strings.Split(string(bytes.TrimLeft(rest, "\x00")), "\x00")
	return args[:min(count, len(args))], nil
}
