package qwen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestConsoleCredentialLockSerializesAcrossProcesses(t *testing.T) {
	if os.Getenv("SUBROUTER_QWEN_LOCK_HELPER") == "1" {
		root := os.Getenv("SUBROUTER_QWEN_LOCK_ROOT")
		ready := os.Getenv("SUBROUTER_QWEN_LOCK_READY")
		if err := os.WriteFile(ready, []byte("ready"), 0o600); err != nil {
			os.Exit(2)
		}
		if err := SaveConsoleCredentialIn(root, "qwen-token:work", ConsoleCredential{AccessToken: "replacement"}); err != nil {
			os.Exit(3)
		}
		os.Exit(0)
	}

	root := t.TempDir()
	ready := filepath.Join(t.TempDir(), "ready")
	lock, err := lockConsoleCredential(root, "qwen-token:work")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestConsoleCredentialLockSerializesAcrossProcesses$")
	cmd.Env = append(os.Environ(),
		"SUBROUTER_QWEN_LOCK_HELPER=1",
		"SUBROUTER_QWEN_LOCK_ROOT="+root,
		"SUBROUTER_QWEN_LOCK_READY="+ready,
	)
	if err := cmd.Start(); err != nil {
		_ = lock.Close()
		t.Fatal(err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = lock.Close()
			t.Fatal("helper did not reach the cross-process lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-waitCh:
		_ = lock.Close()
		t.Fatalf("helper bypassed held cross-process lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-waitCh; err != nil {
		t.Fatal(err)
	}
	credential, err := ExportConsoleCredentialIn(root, "qwen-token:work")
	if err != nil || credential.AccessToken != "replacement" {
		t.Fatalf("serialized replacement = %+v, err %v", credential, err)
	}
}
