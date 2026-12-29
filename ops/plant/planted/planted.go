// Package planted is laid into a copy of the program, never into the program: ops/plant puts a call of it at each place
// where it can plant a fault. All faults are in the one binary, and the file At says which one is on.
//
// The file is a row of bytes that every process of a run maps, whatever its environment: four with the number of the
// fault that is on, then one for each fault, in which the program notes that it came by (1), and that the fault would
// have changed something there (2). A binary that finds no such file behaves as the program does.
package planted

import (
	"cmp"
	"encoding/binary"
	"math/rand/v2"
	"syscall"
)

const At = "/tmp/.planted"

var (
	on    int32 = -1
	notes []byte
)

func init() {
	fd, err := syscall.Open(At, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer syscall.Close(fd)
	var file syscall.Stat_t
	if syscall.Fstat(fd, &file) != nil || file.Size < 5 {
		return
	}
	all, err := syscall.Mmap(fd, 0, int(file.Size), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return
	}
	on, notes = int32(binary.LittleEndian.Uint32(all)), all[4:]
}

func note(fault int32, matters bool) {
	if int(fault) >= len(notes) {
		return
	}
	was := byte(1)
	if matters {
		was = 3
	}
	if notes[fault]|was != notes[fault] {
		notes[fault] |= was
	}
}

// Do is whether a statement runs.
func Do(fault int32) bool { note(fault, true); return fault != on }

func False(fault int32, is bool) bool { note(fault, is); return is && fault != on }

func True(fault int32, is bool) bool { note(fault, !is); return is || fault == on }

func Not(fault int32, is bool) bool { note(fault, true); return is != (fault == on) }

// Less, Most, More and Least are <, <=, > and >=. The fault is the neighbour, which differs only at the bound itself.
func Less[T cmp.Ordered](fault int32, a, b T) bool {
	note(fault, a == b)
	return a < b || fault == on && a == b
}

func Most[T cmp.Ordered](fault int32, a, b T) bool {
	note(fault, a == b)
	return a < b || fault != on && a == b
}

func More[T cmp.Ordered](fault int32, a, b T) bool {
	note(fault, a == b)
	return a > b || fault == on && a == b
}

func Least[T cmp.Ordered](fault int32, a, b T) bool {
	note(fault, a == b)
	return a > b || fault != on && a == b
}

type number interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr | ~float32 | ~float64
}

func Twice[T number](fault int32, n T) T {
	if note(fault, true); fault == on {
		return n + n
	}
	return n
}

func Sum[T number](fault int32, a, b T) T {
	if note(fault, b != 0); fault == on {
		return a - b
	}
	return a + b
}

func Rest[T number](fault int32, a, b T) T {
	if note(fault, b != 0); fault == on {
		return a + b
	}
	return a - b
}

// Lost is an error that nobody hears of.
func Lost(fault int32, err error) error {
	if note(fault, err != nil); fault == on {
		return nil
	}
	return err
}

// Shift is no fault: it draws one random number more, and nobody may notice.
func Shift(fault int32) {
	if note(fault, true); fault == on {
		rand.Uint64()
	}
}
