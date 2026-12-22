package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDiscardingAnInheritedListenerWaitsForSystemd(t *testing.T) {
	directory, err := os.MkdirTemp("/tmp", "subrouter-fdstore-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	notifyPath := filepath.Join(directory, "notify.sock")
	notifyAddress, err := net.ResolveUnixAddr("unixgram", notifyPath)
	if err != nil {
		t.Fatal(err)
	}
	notifyListener, err := net.ListenUnixgram("unixgram", notifyAddress)
	if err != nil {
		t.Fatal(err)
	}
	defer notifyListener.Close()
	if err := notifyListener.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NOTIFY_SOCKET", notifyPath)

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	readNotification := func() (string, []int) {
		t.Helper()
		payload := make([]byte, 256)
		control := make([]byte, unix.CmsgSpace(4*4))
		payloadBytes, controlBytes, flags, _, err := notifyListener.ReadMsgUnix(payload, control)
		if err != nil {
			t.Fatal(err)
		}
		if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
			t.Fatal("systemd descriptor notification was truncated")
		}
		messages, err := unix.ParseSocketControlMessage(control[:controlBytes])
		if err != nil {
			t.Fatal(err)
		}
		var descriptors []int
		for _, message := range messages {
			rights, err := unix.ParseUnixRights(&message)
			if err != nil {
				t.Fatal(err)
			}
			descriptors = append(descriptors, rights...)
		}
		return string(payload[:payloadBytes]), descriptors
	}
	removeResult := make(chan error, 1)
	go func() { removeResult <- removeStoredFrontListener(listener.Addr()) }()
	removeMessage, removeDescriptors := readNotification()
	if !strings.Contains(removeMessage, "FDSTOREREMOVE=1") || len(removeDescriptors) != 0 {
		t.Fatalf("remove notification = %q with descriptors %v", removeMessage, removeDescriptors)
	}
	barrierMessage, barrierDescriptors := readNotification()
	if barrierMessage != "BARRIER=1" || len(barrierDescriptors) != 1 {
		for _, descriptor := range barrierDescriptors {
			_ = unix.Close(descriptor)
		}
		t.Fatalf("remove barrier notification = %q with %d descriptors", barrierMessage, len(barrierDescriptors))
	}
	select {
	case err := <-removeResult:
		_ = unix.Close(barrierDescriptors[0])
		t.Fatalf("descriptor removal returned before barrier acknowledgement: %v", err)
	default:
	}
	if err := unix.Close(barrierDescriptors[0]); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-removeResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("descriptor removal did not finish after barrier acknowledgement")
	}
}
