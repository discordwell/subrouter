package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The installer once put its links over a person's own `sr` without a word. install-daemon has always refused that.
func TestTheInstallerLeavesAPersonsOwnProgramAlone(t *testing.T) {
	requireDeployScriptTools(t, "sh", "curl")
	requireChecksumTool(t)
	assetDir := t.TempDir()
	asset := fmt.Sprintf("subrouter_0.1.52_%s_%s", runtime.GOOS, releaseArchForTest(runtime.GOARCH))
	body := []byte("the program github.com/discordwell/subrouter/cmd/subrouter\n")
	writeExecutableTestFile(t, filepath.Join(assetDir, asset), string(body))
	writeExecutableTestFile(t, filepath.Join(assetDir, "SHA256SUMS"), fmt.Sprintf("%x  %s\n", sha256.Sum256(body), asset))

	const mine = "#!/bin/sh\necho mine\n"
	for _, test := range []struct {
		name  string
		start func(sr string) // what is there before
		kept  bool
	}{
		{"nothing", func(string) {}, false},
		{"a program", func(sr string) { writeExecutableTestFile(t, sr, mine) }, true},
		{"a link to a program", func(sr string) {
			writeExecutableTestFile(t, sr+"-real", mine)
			if err := os.Symlink(sr+"-real", sr); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"the link of an install before", func(sr string) {
			if err := os.Symlink("/gone/bin/subrouter", sr); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a copy of Subrouter", func(sr string) { writeExecutableTestFile(t, sr, string(body)) }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			installDir := t.TempDir()
			sr := filepath.Join(installDir, "sr")
			test.start(sr)
			command := exec.Command(mustLookPath(t, "sh"), filepath.Join("..", "..", "install.sh"))
			command.Env = append(os.Environ(), "SUBROUTER_VERSION=0.1.52", "SUBROUTER_INSTALL_DIR="+installDir,
				"SUBROUTER_INSTALL_ALIASES=1", "SUBROUTER_DOWNLOAD_BASE=file://"+assetDir)
			// Somebody's own updater reads there which version a machine has. Nothing is written unless it is named.
			versions := filepath.Join(t.TempDir(), "etc", "subrouter-version")
			if test.kept {
				command.Env = append(command.Env, "SUBROUTER_VERSION_FILE="+versions)
			}
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("install.sh failed: %v\n%s", err, output)
			}
			if got, _ := os.ReadFile(versions); string(got) != map[bool]string{true: "v0.1.52\n"}[test.kept] {
				t.Errorf("the version file has %q", got)
			}
			want := string(body)
			if test.kept {
				want = mine
			}
			for path, want := range map[string]string{sr: want, filepath.Join(installDir, "cx"): string(body), filepath.Join(installDir, "subrouter"): string(body)} {
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Errorf("%s holds %q (%v), want %q\n%s", filepath.Base(path), got, err, want, output)
				}
			}
			if strings.Contains(string(output), "sr is another program") != test.kept {
				t.Errorf("the installer said:\n%s", output)
			}
		})
	}
}

// 2026-12-29, found in the review: install.sh linked sr and cx over whatever had these names. It puts the program where this system's
// daemon has its own, leaves another tool's name alone, and says what it put where and what comes next.
func TestInstallScriptLeavesAnotherToolsNameAlone(t *testing.T) {
	requireDeployScriptTools(t, "sh", "curl")
	requireChecksumTool(t)
	if os.Geteuid() == 0 {
		t.Skip("root's programs go elsewhere")
	}
	assets, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	asset, body := fmt.Sprintf("subrouter_9.9.9_%s_%s", runtime.GOOS, releaseArchForTest(runtime.GOARCH)), "#!/bin/sh\necho the program\n"
	writeExecutableTestFile(t, filepath.Join(assets, asset), body)
	writeExecutableTestFile(t, filepath.Join(assets, "SHA256SUMS"), fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(body)), asset))
	service, err := personsService()
	if err != nil {
		t.Skip(err)
	}
	program := service.program()
	sr, cx := filepath.Join(filepath.Dir(program), "sr"), filepath.Join(filepath.Dir(program), "cx")
	const theirs = "#!/bin/sh\necho theirs\n"
	putFile(t, sr, theirs)
	older := filepath.Join(home, "bin", "subrouter") // where that of 0.2.0 put it on Linux too
	putFile(t, older, "#!/bin/sh\n# github.com/discordwell/subrouter/cmd/subrouter\necho the old one\n")
	if err := os.Symlink("/gone/subrouter", cx); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(mustLookPath(t, "sh"), filepath.Join("..", "..", "install.sh"))
	command.Env = append(os.Environ(), "SUBROUTER_VERSION=9.9.9", "SUBROUTER_INSTALL_DIR=", "SUBROUTER_DOWNLOAD_BASE=file://"+assets)
	said, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	if text, _ := os.ReadFile(program); string(text) != body {
		t.Errorf("the program is not at %s, where the daemon has it\n%s", program, said)
	}
	if text, _ := os.ReadFile(sr); string(text) != theirs {
		t.Errorf("the other tool's sr is now %q", text)
	}
	if target, _ := os.Readlink(cx); target != program {
		t.Errorf("cx leads to %q", target)
	}
	if !sameFile(older, program) { // or its setup, which sr still calls, puts it back in the daemon's place
		t.Errorf("the release before stays at %s\n%s", older, said)
	}
	for _, word := range []string{program, sr + " is another program", program + " setup"} {
		if !strings.Contains(string(said), word) {
			t.Errorf("it does not say %q:\n%s", word, said)
		}
	}
}

func releaseArchForTest(goarch string) string {
	switch goarch {
	case "arm":
		return "armv7"
	default:
		return goarch
	}
}

func writeExecutableTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func requireDeployScriptTools(t *testing.T, names ...string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX deployment scripts are not runnable on Windows")
	}
	for _, name := range names {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is required for this deployment-script test", name)
		}
	}
}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("look up %s: %v", name, err)
	}
	return path
}

func requireChecksumTool(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sha256sum"); err == nil {
		return
	}
	if _, err := exec.LookPath("shasum"); err == nil {
		return
	}
	t.Skip("sha256sum or shasum is required for this installer test")
}

// What fly-egress.sh proxies prints is pasted into the daemon's environment as it is. A machine that is off, or that is no exit, is not
// in it, or each turn would lose a try there.
func TestTheExitsOnFlyAreReadByTheDaemon(t *testing.T) {
	requireDeployScriptTools(t, "bash", "jq")
	bin := t.TempDir()
	writeExecutableTestFile(t, filepath.Join(bin, "tailscale"), `#!/bin/sh
cat <<'JSON'
{"Peer":{"a":{"DNSName":"fly-egress-nrt.tail1.ts.net.","Tags":["tag:egress"],"Online":true},"b":{"DNSName":"fly-egress-fra.tail1.ts.net.","Tags":["tag:egress"],"Online":true},
"c":{"DNSName":"fly-egress-gru.tail1.ts.net.","Tags":["tag:egress"],"Online":false},"d":{"DNSName":"laptop.tail1.ts.net.","Online":true}}}
JSON
`)
	command := exec.Command(mustLookPath(t, "bash"), filepath.Join("..", "..", "deploy", "fly-egress", "fly-egress.sh"), "proxies")
	command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	said, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBROUTER_CODEX_EGRESS_PROXIES", string(said))
	config, err := codexEgressConfigFromEnvironment(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil || config == nil || fmt.Sprint(config.Proxies) != "[http://fly-egress-fra:3128 http://fly-egress-nrt:3128]" {
		t.Fatalf("the daemon reads %q as %+v, %v", said, config, err)
	}
}
