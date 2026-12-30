//go:build !edge && unix

// Package edge runs the whole program against made-up providers and says which promise of docs/design/promises.md broke.
//
// go test ./internal/edge builds two things and runs the second one: the real program, and a test binary with the tag
// edge. In that binary the program's own serve runs in virtual time, several machines side by side, on a network in
// memory. No product file knows of it: the changes that it takes are made to copies of six files of Go's library, below,
// and only for that binary.
package edge

import (
	"archive/tar"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const module = "github.com/discordwell/subrouter"

// A patch puts text before or in place of one line of Go's library. A Go release that moves the line fails the build.
type patch struct{ file, at, text string }

// Each made-up world must come out the same twice, so what a bubble draws depends on its clock and on nothing else, and
// no thread takes over from another. The rest gives each made-up machine its own network, settings and signals.
var patches = []patch{
	{"runtime/rand.go", "func rand() uint64 {\n", "func rand() uint64 {\n\tif b := getg().bubble; b != nil {\n\t\treturn edgeRand(b.now, 0)\n\t}\n"},
	{"runtime/rand.go", "func cheaprand() uint32 {\n", "func cheaprand() uint32 {\n\tif b := getg().bubble; b != nil {\n\t\treturn uint32(edgeRand(b.now, 1))\n\t}\n"},
	// A worker that leaves gives its memory back. How long a collection takes depends on the computer.
	{"runtime/mheap.go", "func runtime_debug_freeOSMemory() {\n", "func runtime_debug_freeOSMemory() {\n\tif getg().bubble != nil {\n\t\treturn\n\t}\n"},
	{"runtime/rand.go", "// rand32 is uint32(rand()), called from compiler-generated code.\n", `var edgeDraws [5]struct{ now, n int64 }

// edgeRand is the n-th draw of its kind at one instant of a bubble.
//
//go:nosplit
func edgeRand(now int64, kind int) uint64 {
	d := &edgeDraws[kind]
	if d.now != now {
		d.now, d.n = now, 0
	}
	d.n++
	x := uint64(now)*0xa0761d6478bd642f + uint64(d.n)*0x9e3779b97f4a7c15
	hi, lo := math.Mul64(x, x^0xe7037ed1a0b428db)
	hi, lo = math.Mul64(hi^lo^0x8ebc6af09c88c6e3, x^0x589965cc75374cc3)
	return hi ^ lo
}

// EdgeFill gives a bubble the bytes that it asks the system for: its keys decide which box a relay takes first.
func EdgeFill(b []byte) bool {
	bubble := getg().bubble
	if bubble == nil {
		return false
	}
	for i := range b {
		b[i] = byte(edgeRand(bubble.now, 3))
	}
	return true
}

// EdgeSchedule is what ran in the bubble and when, as one number.
var EdgeSchedule uint64

// EdgeSteps is the same step by step, for a world that is played by its seed.
var EdgeSteps *[1 << 22]EdgeStep
var EdgeCount int

type EdgeStep struct {
	Now  int64
	G    uint64
	PC   uintptr
	Why  uint8
}

//go:nosplit
//go:nowritebarrierrec
func edgeStep(gp *g) {
	if gp.machine < 0 {
		return
	}
	EdgeSchedule = (EdgeSchedule ^ uint64(gp.bubble.now) ^ gp.goid<<40) * 0x100000001b3
	if EdgeSteps != nil && EdgeCount < len(EdgeSteps) {
		EdgeSteps[EdgeCount] = EdgeStep{gp.bubble.now, gp.goid, gp.startpc, uint8(gp.waitreason)}
	}
	EdgeCount++
}

// rand32 is uint32(rand()), called from compiler-generated code.
`},
	{"crypto/internal/sysrand/rand.go", "func Read(b []byte) {\n", "func Read(b []byte) {\n\tif runtime.EdgeFill(b) {\n\t\treturn\n\t}\n"},
	{"crypto/internal/sysrand/rand.go", "import (\n", "import (\n\t\"runtime\"\n"},
	// Which of two ready ways a select takes must not depend on what else the runtime draws: its caches of code positions draw
	// too, and there is one for each thread.
	{"runtime/select.go", "\t\tj := cheaprandn(uint32(norder + 1))\n", "\t\tj := cheaprandn(uint32(norder + 1))\n\t\tif b := getg().bubble; b != nil {\n\t\t\tj = uint32(edgeRand(b.now, 4) % uint64(norder+1))\n\t\t}\n"},
	{"runtime/time.go", "\t\t\tt.rand = cheaprand()\n", "\t\t\tt.rand = uint32(edgeRand(getg().bubble.now, 2))\n"},
	{"runtime/mprof.go", "var MemProfileRate int = 512 * 1024", "var MemProfileRate int = 0"},
	{"runtime/proc.go", "const forcePreemptNS = 10 * 1000 * 1000 // 10ms", "const forcePreemptNS = 1 << 60"},
	{"runtime/proc.go", "\t\t// Retake the P if it's there for more than 1 sysmon tick (at least 20us).\n", `		// Only a call that hangs loses its P, or the order of a world would depend on the disk.
		if pd.syscallwhen+5e9 > now {
			if int64(pd.syscalltick) != int64(pp.syscalltick) {
				pd.syscalltick, pd.syscallwhen = uint32(pp.syscalltick), now
			}
			thread.resume()
			goto done
		}
		// Retake the P if it's there for more than 1 sysmon tick (at least 20us).
`},
	// Whoever waits for a mutex is idle too: in a world of its own the holder is another part of the same world, and it may
	// hold the mutex for as long as a provider takes to answer.
	{"runtime/runtime2.go", "var isIdleInSynctest = [len(waitReasonStrings)]bool{\n", "var isIdleInSynctest = [len(waitReasonStrings)]bool{\n\twaitReasonSyncMutexLock: true,\n\twaitReasonSyncRWMutexRLock: true,\n\twaitReasonSyncRWMutexLock: true,\n"},
	{"runtime/runtime2.go", "\tbubble  *synctestBubble\n", "\tbubble  *synctestBubble\n\tmachine int32\n"},
	{"runtime/proc.go", "\t// Assign gp.m before entering _Grunning so running Gs have an M.\n", "\tif gp.bubble != nil {\n\t\tedgeStep(gp)\n\t}\n\t// Assign gp.m before entering _Grunning so running Gs have an M.\n"},
	{"runtime/proc.go", "\t\tnewg.bubble = callergp.bubble\n", "\t\tnewg.bubble = callergp.bubble\n\t\tnewg.machine = callergp.machine\n"},
	{"runtime/synctest.go", "type synctestBubble struct {\n", `// EdgeMachine is the made-up machine that this goroutine runs on. What it starts runs there too.
func EdgeMachine() int32 { return getg().machine }

func EdgeSetMachine(m int32) { getg().machine = m }

// EdgeLid is a closed lid: d passes, and nothing runs and no timer comes nearer.
func EdgeLid(d int64) {
	b := getg().bubble
	systemstack(func() {
		ts := &b.timers
		ts.lock()
		for i := range ts.heap {
			t := ts.heap[i].timer
			t.lock()
			ts.heap[i].when += d
			t.when += d
			t.unlock()
		}
		ts.updateMinWhenHeap()
		if m := ts.minWhenModified.Load(); m != 0 {
			ts.minWhenModified.Store(m + d)
		}
		ts.unlock()
		lock(&b.mu)
		b.now += d
		unlock(&b.mu)
	})
}

type synctestBubble struct {
`},
	{"time/sleep.go", "func AfterFunc(d Duration, f func()) *Timer {\n", `func AfterFunc(d Duration, f func()) *Timer {
	if m := runtime.EdgeMachine(); m != 0 {
		then := f
		f = func() { runtime.EdgeSetMachine(m); then() }
	}
`},
	{"time/sleep.go", "import (\n", "import (\n\t\"runtime\"\n"},
	{"net/dial.go", "func (d *Dialer) DialContext(ctx context.Context, network, address string) (Conn, error) {\n",
		"func (d *Dialer) DialContext(ctx context.Context, network, address string) (Conn, error) {\n\tif EdgeNet != nil {\n\t\treturn EdgeNet.Dial(ctx, d, network, address)\n\t}\n"},
	{"net/dial.go", "func (lc *ListenConfig) Listen(ctx context.Context, network, address string) (Listener, error) {\n",
		"func (lc *ListenConfig) Listen(ctx context.Context, network, address string) (Listener, error) {\n\tif EdgeNet != nil {\n\t\treturn EdgeNet.Listen(network, address)\n\t}\n"},
	{"net/dial.go", "// A Dialer contains options for connecting to an address.\n", `// EdgeTimeout is the error of a dial that took too long, which nobody outside can make.
var EdgeTimeout error = errTimeout

// EdgeNet, when set, is the only network of this process.
var EdgeNet interface {
	Dial(ctx context.Context, d *Dialer, network, address string) (Conn, error)
	Listen(network, address string) (Listener, error)
	Addrs() []Addr
}

// A Dialer contains options for connecting to an address.
`},
	// A page goes out whole. Go cuts the first ones of a connection into pieces of 1,208 bytes, so one that is a byte longer than
	// another would move every packet after it.
	{"crypto/tls/conn.go", "\ttcpMSSEstimate = 1208\n", "\ttcpMSSEstimate = 16 << 10\n"},
	{"net/interface.go", "func InterfaceAddrs() ([]Addr, error) {\n", "func InterfaceAddrs() ([]Addr, error) {\n\tif EdgeNet != nil {\n\t\treturn EdgeNet.Addrs(), nil\n\t}\n"},
	// A server closes its connections in the order in which they came: a map of pointers has another order in each process.
	{"net/http/server.go", "type conn struct {\n", "type conn struct {\n\tedgeNumber int64\n"},
	{"net/http/server.go", "\t\tserver: s,\n\t\trwc:    rwc,\n", "\t\tserver: s,\n\t\trwc:    rwc,\n\t\tedgeNumber: edgeNumbers.Add(1),\n"},
	{"net/http/server.go", "\ts.listenerGroup.Wait()\n\ts.mu.Lock()\n\n\tfor c := range s.activeConn {\n", "\ts.listenerGroup.Wait()\n\ts.mu.Lock()\n\n\tfor _, c := range edgeOrder(s.activeConn) {\n"},
	{"net/http/server.go", "\tquiescent := true\n\tfor c := range s.activeConn {\n", "\tquiescent := true\n\tfor _, c := range edgeOrder(s.activeConn) {\n"},
	{"net/http/server.go", "func (s *Server) newConn(rwc net.Conn) *conn {\n", `var edgeNumbers atomic.Int64

func edgeOrder(conns map[*conn]struct{}) []*conn {
	var all []*conn
	for c := range conns {
		all = append(all, c)
	}
	slices.SortFunc(all, func(a, b *conn) int { return int(a.edgeNumber - b.edgeNumber) })
	return all
}

func (s *Server) newConn(rwc net.Conn) *conn {
`},
	{"syscall/env_unix.go", "func Getenv(key string) (value string, found bool) {\n", "// EdgeEnv, when set, answers for the made-up machine that asks.\nvar EdgeEnv func(key string) (value string, found, mine bool)\n\nfunc Getenv(key string) (value string, found bool) {\n\tif EdgeEnv != nil {\n\t\tif value, found, mine := EdgeEnv(key); mine {\n\t\t\treturn value, found\n\t\t}\n\t}\n"},
	{"syscall/env_unix.go", "func Environ() []string {\n", "// EdgeEnviron, when set, is the whole environment of the made-up machine that asks.\nvar EdgeEnviron func() (all []string, mine bool)\n\nfunc Environ() []string {\n\tif EdgeEnviron != nil {\n\t\tif all, mine := EdgeEnviron(); mine {\n\t\t\treturn all\n\t\t}\n\t}\n"},
	{"syscall/zsyscall_" + runtime.GOOS + "_" + runtime.GOARCH + ".go", "func Flock(fd int, how int) (err error) {\n", "// EdgeFlock, when set, waits for the lock of a file where the clock of a bubble can go on.\nvar EdgeFlock func(fd, how int) error\n\nfunc Flock(fd int, how int) (err error) {\n\tif EdgeFlock != nil && how&(LOCK_NB|LOCK_UN) == 0 {\n\t\treturn EdgeFlock(fd, how)\n\t}\n"},
	{"os/signal/signal.go", "func Notify(c chan<- os.Signal, sig ...os.Signal) {\n", "// EdgeNotify, when set, takes every request for a signal.\nvar EdgeNotify func(chan<- os.Signal)\n\nfunc Notify(c chan<- os.Signal, sig ...os.Signal) {\n\tif EdgeNotify != nil {\n\t\tEdgeNotify(c)\n\t\treturn\n\t}\n"},
	{"os/exec/exec.go", "func (c *Cmd) Run() error {\n", "// EdgeRun, when set, answers for every program that this process would run.\nvar EdgeRun func(*Cmd) (code int, err error)\n\nfunc (c *Cmd) Run() error {\n\tif EdgeRun != nil {\n\t\tif c.ctx != nil && c.ctx.Done() != nil {\n\t\t\tended := make(chan error, 1)\n\t\t\tasked := *c\n\t\t\tasked.ctx = nil\n\t\t\tgo func() { ended <- asked.Run() }()\n\t\t\tselect {\n\t\t\tcase err := <-ended:\n\t\t\t\treturn err\n\t\t\tcase <-c.ctx.Done():\n\t\t\t\treturn &ExitError{ProcessState: os.EdgeExited(-9)}\n\t\t\t}\n\t\t}\n\t\tcode, err := EdgeRun(c)\n\t\tif err == nil && code != 0 {\n\t\t\terr = &ExitError{ProcessState: os.EdgeExited(code)}\n\t\t}\n\t\treturn err\n\t}\n"},
	{"os/exec/exec.go", "func (c *Cmd) Start() error {\n", "// EdgeHelper, when set, stands in for a second process of the program, which does nothing here.\nvar EdgeHelper func(*Cmd) bool\n\nfunc (c *Cmd) Start() error {\n\tif EdgeHelper != nil && EdgeHelper(c) {\n\t\treturn nil\n\t}\n"},
	{"os/exec_posix.go", "type ProcessState struct {\n", "func EdgeExited(code int) *ProcessState {\n\tif code < 0 {\n\t\treturn &ProcessState{status: syscall.WaitStatus(-code), rusage: &syscall.Rusage{}} // killed\n\t}\n\treturn &ProcessState{status: syscall.WaitStatus(code << 8), rusage: &syscall.Rusage{}}\n}\n\ntype ProcessState struct {\n"},
	{"os/file.go", "func (f *File) Write(b []byte) (n int, err error) {\n", "// EdgeFull, when set, says whether the disk under a file has no room.\nvar EdgeFull func(name string) bool\n\nfunc (f *File) Write(b []byte) (n int, err error) {\n\tif EdgeFull != nil && f != nil && len(b) > 0 && EdgeFull(f.name) {\n\t\treturn 0, &PathError{Op: \"write\", Path: f.name, Err: syscall.ENOSPC}\n\t}\n"},
	{"os/file.go", "func OpenFile(name string, flag int, perm FileMode) (*File, error) {\n", "// EdgeOpens, when set, may keep a file from being opened.\nvar EdgeOpens func(name string) error\n\nfunc OpenFile(name string, flag int, perm FileMode) (*File, error) {\n\tif EdgeOpens != nil {\n\t\tif err := EdgeOpens(name); err != nil {\n\t\t\treturn nil, &PathError{Op: \"open\", Path: name, Err: err}\n\t\t}\n\t}\n"},
	{"os/file.go", "\treturn rename(oldpath, newpath)\n", "\terr := rename(oldpath, newpath)\n\tif err == nil && EdgeWritten != nil {\n\t\tEdgeWritten(newpath)\n\t}\n\treturn err\n"},
	{"os/file.go", "func WriteFile(name string, data []byte, perm FileMode) error {\n", "// EdgeWritten, when set, hears of each file that was written or renamed.\nvar EdgeWritten func(name string)\n\nfunc WriteFile(name string, data []byte, perm FileMode) error {\n\tif EdgeWritten != nil {\n\t\tdefer EdgeWritten(name)\n\t}\n"},
	{"os/file_posix.go", "func (f *File) Sync() error {\n", "func (f *File) Sync() error {\n\tif EdgeAlone {\n\t\treturn nil // no made-up machine loses its power\n\t}\n"},
	{"testing/testing.go", "\treturn testBinary == \"1\"\n", "\treturn false // the program must do here what it does for its user\n"},
	{"os/exec.go", "func StartProcess(name string, argv []string, attr *ProcAttr) (*Process, error) {\n", "// EdgeAlone, when set, lets this process start no other.\nvar EdgeAlone bool\n\nfunc StartProcess(name string, argv []string, attr *ProcAttr) (*Process, error) {\n\tif EdgeAlone {\n\t\treturn nil, &PathError{Op: \"fork/exec\", Path: name, Err: ErrNotExist}\n\t}\n"},
}

func TestMain(*testing.M) {
	code, err := build()
	if err != nil {
		fmt.Fprintln(os.Stderr, "internal/edge:", err)
		code = 1
	}
	os.Exit(code) // without m.Run there is no log of what the test read, so go test never answers from its cache
}

// roomForSockets is how long the path of the folder for temporary files may be; in place of a longer one the run takes /tmp. A daemon
// serves no socket whose path is over 98 bytes on a Mac, so with a long path the same story had another tape (2026-12-29). The rest is
// for e-<number>/late-answers25/m12/.subrouter/drain.sock.
const roomForSockets = 44

func build() (int, error) {
	turn, err := staySmall()
	if err != nil {
		return 0, err
	}
	work, err := filepath.EvalSymlinks(os.TempDir())
	if err == nil && len(work) > roomForSockets {
		work, err = filepath.EvalSymlinks("/tmp")
	}
	if err == nil {
		folder := work
		for work = "429"; err == nil && strings.Contains(filepath.Base(work), "429"); { // sr calls each error "throttled" in which that stands
			work, err = os.MkdirTemp(folder, "e-")
		}
	}
	if err != nil {
		return 0, err
	}
	sweep(filepath.Dir(work))
	if err := os.WriteFile(filepath.Join(work, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		return 0, err
	}
	defer cleanUp(work)
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	go func() {
		<-stopped
		if p := running.Load(); p != nil {
			_ = syscall.Kill(-p.Pid, syscall.SIGKILL) // with the worlds that it is playing
			time.Sleep(300 * time.Millisecond)
		}
		cleanUp(work)
		os.Exit(1)
	}()
	here, err := os.Getwd()
	if err != nil {
		return 0, err
	}
	root := filepath.Join(here, "..", "..")
	fmt.Println(versions(root))
	replace := map[string]string{}
	put := func(name, file, text string) error {
		copied := filepath.Join(work, "src", file)
		replace[name] = copied
		if err := os.MkdirAll(filepath.Dir(copied), 0o755); err != nil {
			return err
		}
		return os.WriteFile(copied, []byte(text), 0o644)
	}
	// A fault to plant: a patch of product files, for both binaries.
	product := map[string]string{}
	if fault := os.Getenv("EDGE_FAULT"); fault != "" {
		if product, err = planted(root, work, fault); err != nil {
			return 0, err
		}
	}
	for file, copied := range product {
		replace[filepath.Join(root, file)] = copied
	}
	overlay := func(name string) (string, error) {
		text, _ := json.Marshal(map[string]any{"Replace": replace})
		return filepath.Join(work, name), os.WriteFile(filepath.Join(work, name), text, 0o644)
	}
	// go refuses to replace a file under its module cache, where a downloaded Go lives, so it is reached by a link.
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return 0, err
	}
	linked := filepath.Join(work, "go")
	if err := os.Symlink(strings.TrimSpace(string(goroot)), linked); err != nil {
		return 0, err
	}
	run := func(args ...string) error {
		c := exec.Command(filepath.Join(linked, "bin", "go"), args...)
		c.Dir, c.Stdout, c.Stderr = root, os.Stderr, os.Stderr
		c.Env = append(os.Environ(), "GOROOT="+linked, "GOTOOLCHAIN=local", "CGO_ENABLED=0")
		if err := c.Run(); err != nil {
			return fmt.Errorf("go %s: %w", strings.Join(args, " "), err)
		}
		return nil
	}
	// The real program. On macOS two things are not settings: the certificates that it trusts, which are the system's, and
	// the path of the Keychain's tool. So there it gets one more file, and one line of Go's library is another.
	if runtime.GOOS == "darwin" {
		if err := put(filepath.Join(root, "cmd/subrouter/edge_roots.go"), "roots.go", trustTheFake); err != nil {
			return 0, err
		}
		text, err := os.ReadFile(filepath.Join(linked, "src/os/exec.go"))
		if err != nil {
			return 0, err
		}
		start := "\ttestlog.Open(name)\n"
		if strings.Count(string(text), start) != 1 {
			return 0, fmt.Errorf("os/exec.go of this Go does not start a program as it did")
		}
		if err := put(filepath.Join(linked, "src/os/exec.go"), "program-exec.go", strings.Replace(string(text), start, start+"\tif tool := Getenv(\"EDGE_SECURITY\"); tool != \"\" && name == \"/usr/bin/security\" {\n\t\tname = tool\n\t}\n", 1)); err != nil {
			return 0, err
		}
		if err := os.WriteFile(filepath.Join(work, "security.go"), []byte(keychain), 0o644); err != nil {
			return 0, err
		}
		if err := run("build", "-trimpath", "-o", filepath.Join(work, "security"), filepath.Join(work, "security.go")); err != nil {
			return 0, err
		}
	}
	list, err := overlay("program.json")
	if err != nil {
		return 0, err
	}
	if err := run("build", "-trimpath", "-overlay", list, "-o", filepath.Join(work, "subrouter"), "./cmd/subrouter"); err != nil {
		return 0, err
	}
	if runtime.GOOS == "linux" && !slices.Contains(os.Args, "-test.short=true") { // for the stories that say slowly
		if err := run("build", "-trimpath", "-overlay", list, "-ldflags", "-X "+module+"/internal/buildversion.version=v9.9.100001 -X "+module+"/internal/buildversion.commit=0123456789ab", "-o", filepath.Join(work, "numbered"), "./cmd/subrouter"); err != nil {
			return 0, err
		}
	}
	delete(replace, filepath.Join(linked, "src/os/exec.go"))
	for variable, name := range map[string]string{"EDGE_UPSTREAM": "upstream", "EDGE_RELEASE": "release"} {
		if commit := os.Getenv(variable); commit != "" && runtime.GOOS == "linux" {
			if err := asItWas(root, filepath.Join(work, "src", name), commit, filepath.Join(work, name)); err != nil {
				return 0, fmt.Errorf("%s=%s: %w", variable, commit, err)
			}
		}
	}
	// The same program as a package, which a test can call.
	files, err := filepath.Glob(filepath.Join(root, "cmd/subrouter/*.go"))
	if err != nil {
		return 0, err
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		from := file
		if copied := product["cmd/subrouter/"+filepath.Base(file)]; copied != "" {
			from = copied
		}
		text, err := os.ReadFile(from)
		if err != nil {
			return 0, err
		}
		if err := put(filepath.Join(here, "program", filepath.Base(file)), "program/"+filepath.Base(file), inTheLab(filepath.Base(file), string(text))); err != nil {
			return 0, err
		}
	}
	if err := put(filepath.Join(here, "program/edge_run.go"), "program/edge_run.go", "package program\n\n"+runs(module)); err != nil {
		return 0, err
	}
	for file := range remembers {
		text, err := os.ReadFile(cmp.Or(product[file], filepath.Join(root, file)))
		if err != nil {
			return 0, err
		}
		if err := put(filepath.Join(root, file), "remembers/"+file, forgetting(file, string(text))); err != nil {
			return 0, err
		}
	}
	commits := append(strings.Split(os.Getenv("EDGE_OLD"), ","), "", "")
	for i, folder := range []string{"older", "third"} {
		if err := older(root, here, folder, commits[i], put); err != nil {
			return 0, err
		}
	}
	library := map[string]string{}
	for _, p := range patches {
		text := library[p.file]
		if text == "" {
			raw, err := os.ReadFile(filepath.Join(linked, "src", p.file))
			if err != nil {
				return 0, err
			}
			text = string(raw)
		}
		if strings.Count(text, p.at) != 1 {
			return 0, fmt.Errorf("%s of this Go has %d of the line that a patch goes to, not one: %q", p.file, strings.Count(text, p.at), p.at)
		}
		library[p.file] = strings.Replace(text, p.at, p.text, 1)
	}
	for file, text := range library {
		if err := put(filepath.Join(linked, "src", file), "library/"+file, text); err != nil {
			return 0, err
		}
	}
	if list, err = overlay("edge.json"); err != nil {
		return 0, err
	}
	test := []string{"test", "-c", "-trimpath", "-vet=off", "-tags", "edge", "-overlay", list, "-o", filepath.Join(work, "edge")}
	// EDGE_COVER=<folder> keeps which lines of the program ran in the lab: go tool covdata textfmt -i=<folder> -o=<file>.
	if folder := os.Getenv("EDGE_COVER"); folder != "" {
		if err := os.Mkdir(filepath.Join(work, "cover"), 0o755); err != nil {
			return 0, err
		}
		defer os.CopyFS(folder, os.DirFS(filepath.Join(work, "cover")))
		test = append(test, "-covermode=atomic", "-coverpkg=./internal/proxy,./internal/accounts,./internal/budget,./internal/agents/claude,./selectacct,./session")
	}
	if err := run(append(test, "./internal/edge")...); err != nil {
		return 0, err
	}
	inner, err := fenced(work, here)
	if err != nil {
		return 0, err
	}
	inner.Dir, inner.Stdout, inner.Stderr = here, os.Stdout, os.Stderr
	if inner.SysProcAttr == nil {
		inner.SysProcAttr = &syscall.SysProcAttr{}
	}
	inner.SysProcAttr.Setpgid = true
	if turn != nil {
		inner.ExtraFiles = append(inner.ExtraFiles, turn)
	}
	sweeper, err := sweepsAfter(work)
	if err != nil {
		return 0, err
	}
	defer sweeper.Close()
	if err := inner.Start(); err != nil {
		return 0, err
	}
	running.Store(inner.Process)
	_ = inner.Wait()
	return inner.ProcessState.ExitCode(), nil
}

// sweepsAfter ends whatever still runs out of the folder of this run once the run is over, also where it was killed. On 2026-12-30 two
// daemons of a story had run for hours, and a relay that sr host attach starts outlives its parents by design.
func sweepsAfter(work string) (sweeper io.Closer, err error) {
	if !filepath.IsAbs(work) || work == "/" {
		return nil, fmt.Errorf("%q is no folder of a run, and everything in it would be ended", work)
	}
	c := exec.Command("/bin/sh", "-c", `cat > /dev/null; sleep 1; pkill -9 -f "^$0/"`, work)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if sweeper, err = c.StdinPipe(); err == nil {
		err = c.Start()
	}
	return sweeper, err
}

// staySmall keeps the net to one run at a time on a Mac, with four worlds or stories side by side, two compilers, and
// the lowest priority but four. Somebody works there: such load once made a sign-in fail (2026-12-22). A large round
// belongs on GitHub.
//
// The turn is a lock on the folder for temporary files. The run and its worlds inherit it, so it ends with the last of
// them, however they end.
func staySmall() (turn *os.File, err error) {
	if runtime.GOOS != "darwin" {
		return nil, nil
	}
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, 15)
	os.Setenv("GOFLAGS", strings.TrimSpace(os.Getenv("GOFLAGS")+" -p=2"))
	if runtime.GOMAXPROCS(0) > 4 {
		os.Setenv("GOMAXPROCS", "4")
	}
	if turn, err = os.Open(os.TempDir()); err != nil {
		return nil, err
	}
	if syscall.Flock(int(turn.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		return turn, nil
	}
	began := time.Now()
	fmt.Println("Another run of the net is going on this Mac, and this one waits for it. The wait counts as time of this run (-timeout).")
	for err = syscall.EINTR; err == syscall.EINTR; {
		err = syscall.Flock(int(turn.Fd()), syscall.LOCK_EX)
	}
	fmt.Println("It waited", time.Since(began).Round(time.Second))
	return turn, err
}

// versions is the first line of every run: what it plays, read from git. A result once named another version than the one
// that had been played (2026-12-22).
func versions(root string) string {
	git := func(args ...string) string {
		c := exec.Command("git", args...)
		c.Dir = root
		out, err := c.Output()
		if err != nil {
			return "unknown"
		}
		return strings.TrimSpace(string(out))
	}
	name := func(args ...string) string {
		return git(append([]string{"log", "-1", "--abbrev=8", "--format=%h (%<(60,trunc)%s)"}, args...)...)
	}
	program := []string{"--", ":/", ":!/internal/edge", ":!/docs", ":!/ops", ":!/.github", ":!*.md", ":!*_test.go"}
	said := "The net plays " + git("rev-parse", "--short=8", "HEAD")
	if git("rev-parse", "--is-shallow-repository") == "false" {
		said += ", whose program is that of " + name(program...)
	}
	if git(append([]string{"status", "--porcelain"}, program...)...) != "" {
		said += ", with changes that are not committed"
	}
	if fault := os.Getenv("EDGE_FAULT"); fault != "" {
		said += ", with the fault " + filepath.Base(fault)
	}
	for _, commit := range strings.Split(os.Getenv("EDGE_OLD")+","+os.Getenv("EDGE_UPSTREAM")+","+os.Getenv("EDGE_RELEASE"), ",") {
		if commit != "" {
			said += ", beside " + name(commit)
		}
	}
	return said
}

// older puts another version of the program beside this one, as it was at a commit, under import paths of its own: the
// lab updates machines from one to the other and back. Without a commit there is a stub.
func older(root, here, folder, commit string, put func(name, file, text string) error) error {
	place := func(file, text string) error {
		return put(filepath.Join(here, folder, file), folder+"/"+file, text)
	}
	named := "\nconst Commit = " + strconv.Quote(commit[:min(8, len(commit))]) + "\n"
	if commit == "" {
		return place("program/edge_run.go", "package program\n"+named+"\nfunc Run(...string) error { panic(\"no EDGE_OLD\") }\n")
	}
	git := exec.Command("git", "archive", "--format=tar", commit, "account", "cmd/subrouter", "internal", "selectacct", "session")
	git.Dir, git.Stderr = root, os.Stderr
	packed, err := git.Output()
	if err != nil {
		return fmt.Errorf("EDGE_OLD=%s: git archive: %w", commit, err)
	}
	for files := tar.NewReader(bytes.NewReader(packed)); ; {
		f, err := files.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if f.Typeflag != tar.TypeReg || strings.HasSuffix(f.Name, "_test.go") || strings.HasPrefix(f.Name, "internal/edge/") {
			continue
		}
		raw, err := io.ReadAll(files)
		if err != nil {
			return err
		}
		name, text := f.Name, string(raw)
		if strings.HasSuffix(name, ".go") {
			text = strings.ReplaceAll(text, `"`+module+`/`, `"`+module+`/internal/edge/`+folder+`/`)
		}
		text = forgetting(name, text)
		if in, ok := strings.CutPrefix(name, "cmd/subrouter/"); ok {
			name, text = "program/"+in, inTheLab(in, text)
		}
		if err := place(name, text); err != nil {
			return err
		}
	}
	return place("program/edge_run.go", "package program\n\n"+runs(module+"/internal/edge/"+folder)+named)
}

// remembers are the files that keep what a provider said for as long as their process lives, and how each forgets it. In the lab a
// daemon starts anew in the same process.
var remembers = map[string]string{
	"internal/agents/claude/setup_token.go": "notServed.Clear()",
	"internal/agents/grok/store.go":         "discoveryCache = nil",
}

// forgetting is the text of a file with its EdgeForgets. A build that does not remember that, not yet or no longer, forgets nothing.
func forgetting(file, text string) string {
	forgets, ok := remembers[file]
	if !ok {
		return text
	}
	if !strings.Contains(text, forgets[:strings.IndexAny(forgets, ". ")]) {
		forgets = ""
	}
	return text + "\nfunc EdgeForgets() { " + forgets + " }\n"
}

// runs is how the lab calls the program whose packages lie under a path.
func runs(under string) string {
	return "import (\n\t\"" + under + "/internal/agents/claude\"\n\t\"" + under + "/internal/agents/grok\"\n)\n\n" +
		"func Run(args ...string) error {\n\tif len(args) > 0 && args[0] == \"serve\" {\n\t\tclaude.EdgeForgets()\n\t\tgrok.EdgeForgets()\n\t}\n\treturn run(args)\n}\n"
}

// asItWas builds the program that this one was forked from, or its last release, as people have it: from its commit, with its own modules.
func asItWas(root, source, commit, program string) error {
	if err := os.MkdirAll(source, 0o755); err != nil {
		return err
	}
	for _, step := range [][]string{{root, "git", "archive", "--format=tar", "-o", program + ".tar", commit}, {source, "tar", "-xf", program + ".tar"},
		{source, "go", "build", "-trimpath", "-o", program, "./cmd/subrouter"}} {
		c := exec.Command(step[1], step[2:]...)
		c.Dir, c.Env = step[0], append(os.Environ(), "CGO_ENABLED=0")
		if out, err := c.CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w\n%s", strings.Join(step[1:], " "), err, out)
		}
	}
	return nil
}

var packageMain = regexp.MustCompile(`(?m)^package main$`)

// inTheLab is a file of the program in the package that a test can call. The lab makes Unix sockets up, so the kernel does not
// know who is at the other end of one.
func inTheLab(file, text string) string {
	if file == "unix_peer_"+runtime.GOOS+".go" {
		return "package program\n\nimport \"net\"\n\nfunc unixPeerCredentials(net.Conn) (unixPeer, error) { return unixPeer{}, errUnixPeerUnsupported }\n"
	}
	if file == "machine_memory.go" { // how much the computer that plays has left is no part of a world
		text = strings.Replace(text, "func machineMemory(what string) int64 {\n", "func machineMemory(what string) int64 {\n\tif what == \"MemAvailable\" {\n\t\treturn 0\n\t}\n", 1)
	}
	return packageMain.ReplaceAllString(text, "package program")
}

var running atomic.Pointer[os.Process]

// cleanUp leaves nothing of a run, but for the tape and the logs of a world that somebody asked for by its seed.
func cleanUp(work string) {
	if !slices.ContainsFunc(os.Args, func(arg string) bool { return strings.HasPrefix(strings.TrimLeft(arg, "-"), "seed") }) {
		os.RemoveAll(work)
		return
	}
	for _, built := range []string{"src", "fault", "edge", "subrouter", "upstream", "upstream.tar", "release", "release.tar", "security", "security.go", "edge.json", "program.json", "go", "pid", "home", "tmp"} {
		os.RemoveAll(filepath.Join(work, built))
	}
	fmt.Println("The tape, and what each machine logged, are in", work)
}

// sweep removes what a run left that was killed before it could clean up.
func sweep(folder string) {
	left, _ := filepath.Glob(filepath.Join(folder, "e-*", "pid"))
	for _, file := range left {
		text, _ := os.ReadFile(file)
		if pid, err := strconv.Atoi(string(text)); err == nil && syscall.Kill(pid, 0) == syscall.ESRCH {
			os.RemoveAll(filepath.Dir(file))
		}
	}
}

const trustTheFake = `package main

import (
	"crypto/x509"
	"os"
)

func init() {
	pool := x509.NewCertPool()
	pem, _ := os.ReadFile(os.Getenv("SSL_CERT_FILE"))
	pool.AppendCertsFromPEM(pem)
	x509.SetFallbackRoots(pool)
}
`

// keychain answers for macOS's security, with a folder in the asker's home.
const keychain = `package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	flags := map[string]string{}
	for i := 2; i+1 < len(os.Args); i += 1 {
		flags[os.Args[i]] = os.Args[i+1]
	}
	dir := filepath.Join(os.Getenv("HOME"), "keychain")
	item := filepath.Join(dir, fmt.Sprintf("%x", sha256.Sum256([]byte(flags["-s"]+"\x00"+flags["-a"]))))
	secret, err := os.ReadFile(item)
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "security: SecKeychainSearchCopyNext: The specified item could not be found in the keychain.")
		os.Exit(44)
	case os.Args[1] == "find-generic-password":
		fmt.Println(string(secret))
	case os.Args[1] == "delete-generic-password":
		err = os.Remove(item)
	}
	if err != nil {
		os.Exit(1)
	}
}
`

// planted is the product files that a patch changes, each with its changed copy.
func planted(root, work, fault string) (map[string]string, error) {
	text, err := os.ReadFile(fault)
	if err != nil {
		return nil, err
	}
	copies := filepath.Join(work, "fault")
	changed := map[string]string{}
	for line := range strings.Lines(string(text)) {
		file, ok := strings.CutPrefix(strings.TrimSpace(line), "+++ b/")
		if !ok {
			continue
		}
		changed[file] = filepath.Join(copies, file)
		if err := os.MkdirAll(filepath.Dir(changed[file]), 0o755); err != nil {
			return nil, err
		}
		was, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(changed[file], was, 0o644); err != nil {
			return nil, err
		}
	}
	apply := exec.Command("patch", "-s", "-p1", "-i", fault)
	apply.Dir = copies
	if out, err := apply.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("the fault %s does not apply: %w\n%s", fault, err, out)
	}
	return changed, nil
}
