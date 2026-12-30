//go:build darwin

package main

import (
	"debug/macho"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"
)

const supervisorCSOpsCDHash = 5

// executableIdentityForProcess goes by the hash of the program's signature, and where it has none by the UUID that Go's linker gives each
// build. Only a Mac with an Apple chip needs a signature, so the linker signs for no other: until 2026-12-30 no daemon started on an
// Intel one.
func executableIdentityForProcess(pid int) (processExecutableIdentity, error) {
	start, err := darwinProcessStartIdentity(pid)
	if err != nil {
		return processExecutableIdentity{}, err
	}
	digest := make([]byte, 20)
	_, _, errno := syscall.Syscall6(
		syscall.SYS_CSOPS,
		uintptr(pid),
		supervisorCSOpsCDHash,
		uintptr(unsafe.Pointer(&digest[0])),
		uintptr(len(digest)),
		0,
		0,
	)
	if errno == syscall.EBADEXEC { // not signed
		const procPIDUniqIdentifierInfo, uniqIdentifierInfoSize = 17, 56 // which begins with the UUID
		info, err := darwinProcessInfo(pid, procPIDUniqIdentifierInfo, uniqIdentifierInfoSize)
		if err != nil {
			return processExecutableIdentity{}, err
		}
		return processExecutableIdentity{Kind: "darwin-uuid", Value: hex.EncodeToString(info[:16]), StartIdentity: start}, nil
	}
	if errno != 0 {
		return processExecutableIdentity{}, fmt.Errorf("csops(CS_OPS_CDHASH) for pid %d: %w", pid, errno)
	}
	return processExecutableIdentity{Kind: "darwin-cdhash-sha256", Value: hex.EncodeToString(digest), StartIdentity: start}, nil
}

// identityOfFile is the Value of a process that runs the file at path, or "" when there is no such program.
func identityOfFile(path string) string {
	said, _ := exec.Command("/usr/bin/codesign", "-dvvv", path).CombinedOutput()
	_, after, _ := strings.Cut(string(said), "\nCDHash=")
	if hash, _, _ := strings.Cut(after, "\n"); hash != "" {
		return hash
	}
	program, err := macho.Open(path)
	if err != nil {
		return ""
	}
	defer program.Close()
	const loadUUID = 0x1b
	for _, load := range program.Loads {
		if raw := load.Raw(); len(raw) >= 24 && program.ByteOrder.Uint32(raw) == loadUUID {
			return hex.EncodeToString(raw[8:24])
		}
	}
	return ""
}

// darwinProcessInfo is what the kernel says of a process in one of its structures (proc_pidinfo).
func darwinProcessInfo(pid, what, size int) ([]byte, error) {
	info := make([]byte, size)
	const callPIDInfo = 2 // PROC_INFO_CALL_PIDINFO
	n, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, callPIDInfo, uintptr(pid), uintptr(what), 0, uintptr(unsafe.Pointer(&info[0])), uintptr(size))
	if errno != 0 {
		return nil, fmt.Errorf("proc_pidinfo(%d) for pid %d: %w", what, pid, errno)
	}
	if n != uintptr(size) {
		return nil, fmt.Errorf("proc_pidinfo(%d) for pid %d returned %d bytes", what, pid, n)
	}
	return info, nil
}

func darwinProcessStartIdentity(pid int) (string, error) {
	// PROC_PIDTBSDINFO's start-time fields are at byte offsets 120 and 128 in
	// proc_bsdinfo on macOS. Querying the kernel binds a reused numeric PID to
	// the exact process generation whose executable identity we attest.
	const (
		procPIDTBSDInfo = 3
		bsdInfoSize     = 136
	)
	buffer, err := darwinProcessInfo(pid, procPIDTBSDInfo, bsdInfoSize)
	if err != nil {
		return "", err
	}
	seconds := binary.LittleEndian.Uint64(buffer[120:128])
	microseconds := binary.LittleEndian.Uint64(buffer[128:136])
	if seconds == 0 {
		return "", fmt.Errorf("process start identity unavailable for pid %d", pid)
	}
	return fmt.Sprintf("darwin:%d:%d", seconds, microseconds), nil
}
