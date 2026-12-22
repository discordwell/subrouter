//go:build !edge

package edge

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// fence is a network of its own, which holds a loopback and nothing else.
func fence(work, _ string, _ int, _ bool, args []string) (*exec.Cmd, error) {
	alone := &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET, GidMappingsEnableSetgroups: false,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}}, GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}}
	try := exec.Command("/bin/true")
	try.SysProcAttr = alone
	c := exec.Command(filepath.Join(work, "edge"), args...)
	if try.Run() == nil {
		c.SysProcAttr = alone
		return c, nil
	}
	// A container without a network will do as well.
	found, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, i := range found {
		if i.Flags&net.FlagLoopback == 0 && i.Flags&net.FlagUp != 0 {
			return nil, errors.New("this machine lets no program make a network of its own, so the run could reach a real provider: allow it with sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0, or run in a container with --network none")
		}
	}
	return c, nil
}
