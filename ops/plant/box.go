//go:build linux

package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// A box is where one program runs that may do anything wrong: with a network that holds a loopback and nothing else, a
// /tmp of its own, no other process in sight, and the rest of the disk to read only. Whatever it leaves ends with it.
type box struct {
	Args   []string
	Env    []string
	Dir    string
	Fault  int
	Faults int
	Put    map[string]string // links in the box, and what they lead to. A folder leads nowhere
	Memory int               // bytes that its programs may hold
}

const tooMuch = 97 // the box's exit code when its programs hold more memory than they may

// command is a box about to run. What it writes comes to stdout, and the notes of the planted program to the file notes, if there is one.
func (b box) command(notes *os.File) (*exec.Cmd, error) {
	text, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	c := exec.Command("/proc/self/exe", "in-a-box")
	c.Stdin = strings.NewReader(string(text))
	c.Env = []string{}
	if notes != nil {
		c.ExtraFiles = []*os.File{notes}
		c.Env = append(c.Env, "NOTES=3")
	}
	uid, gid := os.Getuid(), os.Getgid()
	c.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS | syscall.CLONE_NEWNET | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: uid, HostID: uid, Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: gid, HostID: gid, Size: 1}},
		AmbientCaps: []uintptr{capNetAdmin, capSysAdmin},
		Pdeathsig:   syscall.SIGKILL,
	}
	return c, nil
}

const (
	capNetAdmin = 12
	capSysAdmin = 21
)

// inABox is the first process of a box. It shuts the box, starts the program, and tidies up after it.
func inABox() int {
	var b box
	if err := json.NewDecoder(os.Stdin).Decode(&b); err != nil {
		return complain(err)
	}
	if err := shut(b); err != nil {
		return complain(err)
	}
	quiet, _ := os.Open(os.DevNull)
	pid, err := syscall.ForkExec(b.Args[0], b.Args, &syscall.ProcAttr{Dir: b.Dir, Env: b.Env, Files: []uintptr{quiet.Fd(), 1, 2}})
	if err != nil {
		return complain(fmt.Errorf("%s: %w", b.Args[0], err))
	}
	go watchMemory(b.Memory)
	// Whoever loses its parent becomes a child of this process, and a test may ask whether it is gone.
	var how syscall.WaitStatus
	for {
		done, err := syscall.Wait4(-1, &how, 0, nil)
		if err != nil && err != syscall.EINTR {
			return complain(err)
		}
		if done == pid {
			break
		}
	}
	if fd, _ := strconv.Atoi(os.Getenv("NOTES")); fd > 0 {
		notes, err := os.ReadFile(planted)
		if err == nil {
			_, err = os.NewFile(uintptr(fd), "notes").Write(notes[4:])
		}
		if err != nil {
			return complain(err)
		}
	}
	if how.Signaled() {
		return 128 + int(how.Signal())
	}
	return how.ExitStatus()
}

const planted = "/tmp/.planted" // planted.At

func complain(err error) int {
	fmt.Fprintln(os.Stderr, "the box:", err)
	return 96
}

func shut(b box) error {
	const (
		mountSetattr  = 442
		atRecursive   = 0x8000
		readOnly      = 1
		prCapAmbient  = 47
		clearAll      = 4
		interfaceUp   = 0x1
		getFlags      = 0x8913
		setFlags      = 0x8914
		nowhere       = ^uintptr(99) // AT_FDCWD
		sizeOfSetattr = 32
	)
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("mounts of its own: %w", err)
	}
	root := []byte("/\x00")
	set := [4]uint64{readOnly}
	if _, _, e := syscall.Syscall6(mountSetattr, nowhere, uintptr(unsafe.Pointer(&root[0])), atRecursive, uintptr(unsafe.Pointer(&set)), sizeOfSetattr, 0); e != 0 {
		return fmt.Errorf("the disk to read only: %w", e)
	}
	if err := syscall.Mount("tmpfs", "/tmp", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "size=2g,mode=1777"); err != nil {
		return fmt.Errorf("a /tmp of its own: %w", err)
	}
	if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
		return fmt.Errorf("a /proc of its own: %w", err)
	}
	s, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(s)
	var lo struct {
		name  [16]byte
		flags uint16
		_     [22]byte
	}
	copy(lo.name[:], "lo")
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(s), getFlags, uintptr(unsafe.Pointer(&lo))); e != 0 {
		return fmt.Errorf("the loopback: %w", e)
	}
	lo.flags |= interfaceUp
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(s), setFlags, uintptr(unsafe.Pointer(&lo))); e != 0 {
		return fmt.Errorf("the loopback: %w", e)
	}
	notes := make([]byte, 4+b.Faults)
	binary.LittleEndian.PutUint32(notes, uint32(b.Fault))
	if err := os.WriteFile(planted, notes, 0o600); err != nil {
		return err
	}
	for link, to := range b.Put {
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			return err
		}
		if to == "" {
			err = os.Mkdir(link, 0o700)
		} else {
			err = os.Symlink(to, link)
		}
		if err != nil && !os.IsExist(err) {
			return err
		}
	}
	// The program is somebody without any rights in here, as it is outside.
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prCapAmbient, clearAll, 0, 0, 0, 0); e != 0 {
		return e
	}
	return nil
}

// watchMemory ends the box when its programs hold too much: a fault may well ask for all there is.
func watchMemory(most int) {
	for {
		time.Sleep(250 * time.Millisecond)
		held := 0
		all, _ := filepath.Glob("/proc/[0-9]*/statm")
		for _, file := range all {
			text, _ := os.ReadFile(file)
			if f := strings.Fields(string(text)); len(f) > 1 {
				pages, _ := strconv.Atoi(f[1])
				held += pages * os.Getpagesize()
			}
		}
		if held > most {
			io.WriteString(os.Stdout, "\nthe box: its programs hold too much memory\n")
			os.Exit(tooMuch)
		}
	}
}
