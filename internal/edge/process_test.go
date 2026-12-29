//go:build edge

package edge

import (
	"bufio"
	"cmp"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Proc is a machine that runs the program as people do: the built binary, in a home of its own, in real time.
type Proc struct {
	w       *World
	name    string
	home    string
	port    int
	env     []string
	args    []string
	cmd     *exec.Cmd
	log     *os.File
	doorURL string
	program string   // the file that it runs, this build's if none is named
	held    *os.File // the socket of its address, where systemd opened it
}

// portsLeft are those that the fence lets this run use. A play gives its own back when it has ended.
var portsLeft = sync.OnceValue(func() chan int {
	first, left := must1(strconv.Atoi(os.Getenv("EDGE_PORTS"))), make(chan int, 60)
	for n := range cap(left) {
		left <- first + n
	}
	return left
})

func freePort() int {
	select {
	case port := <-portsLeft():
		return port
	default:
		panic("more daemons at a time than the fence has ports for")
	}
}

// serveAsProxy puts the providers behind an HTTPS proxy, which the program is told of by its settings. It opens a tunnel
// for the name that the program asks for, and the fake is at the end of each.
func (w *World) serveAsProxy(ca authority) (address string, stop func()) {
	port := freePort()
	l := must1(net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)))
	tunnels := &memListener{n: newMemNet(), conns: make(chan net.Conn), done: make(chan struct{})}
	s := &http.Server{Handler: w, ConnContext: withWire, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, 0)}
	go s.Serve(wires{tunnels, &tls.Config{Certificates: []tls.Certificate{ca.cert}}, w})
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				r, err := http.ReadRequest(bufio.NewReader(c))
				w.mu.Lock()
				down := w.down
				w.mu.Unlock()
				if err != nil || r.Method != "CONNECT" || down {
					c.Close()
					return
				}
				fmt.Fprint(c, "HTTP/1.1 200 OK\r\n\r\n")
				select {
				case tunnels.conns <- c:
				case <-tunnels.done:
					c.Close()
				}
			}()
		}
	}()
	return "http://" + l.Addr().String(), func() { l.Close(); s.Close(); portsLeft() <- port }
}

func (p *Proc) call(method, path string, body any) (int, []byte) {
	return ask(&http.Client{Transport: &http.Transport{}}, method, p.doorURL+path, body)
}

func (p *Proc) up() {
	p.cmd = exec.Command(cmp.Or(p.program, filepath.Join(workFolder, "subrouter")), p.args...)
	if p.held != nil { // systemd names the process that the sockets are for, which it knows once that runs
		p.cmd = exec.Command("/bin/sh", append([]string{"-c", `LISTEN_FDS=1 LISTEN_PID=$$ exec "$0" "$@"`, cmp.Or(p.program, filepath.Join(workFolder, "subrouter"))}, p.args...)...)
		p.cmd.ExtraFiles = []*os.File{p.held}
	}
	p.cmd.Env, p.cmd.Stdout, p.cmd.Stderr = p.env, p.log, p.log
	must(p.cmd.Start())
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		// A socket that systemd holds takes a connection while nobody is there to answer it.
		if code, _ := ask(&http.Client{Transport: &http.Transport{}, Timeout: 2 * time.Second}, "GET", p.doorURL+"/_subrouter/health", nil); code == 200 {
			return
		}
	}
	log, _ := os.ReadFile(p.log.Name())
	panic(fmt.Sprintf("%s: the program did not answer its health route within 30 seconds\n%s", p.name, log[max(0, len(log)-4000):]))
}

func (p *Proc) down() error {
	must(p.cmd.Process.Signal(syscall.SIGTERM))
	left := make(chan error, 1)
	go func() { left <- p.cmd.Wait() }()
	select {
	case err := <-left:
		return err
	case <-time.After(40 * time.Second):
		_ = p.cmd.Process.Kill()
		return errors.New("it did not leave within 40 seconds")
	}
}

func (p *Proc) restart() {
	if err := p.down(); err != nil {
		p.w.tape.line("%s left: %v", p.name, err)
	}
	p.up()
}

func (p *Proc) hold(accounts ...*Account) {
	p.w.mu.Lock()
	p.w.add(accounts...)
	p.w.mu.Unlock()
	for _, a := range accounts {
		if code, out := p.call("POST", "/_subrouter/account-import", a.imported()); code >= 300 {
			log, _ := os.ReadFile(p.log.Name())
			panic(fmt.Sprintf("%s does not take %s: %d %s\n%s", p.name, a.Name, code, out, log[max(0, len(log)-4000):]))
		}
	}
	p.settle()
}

func (p *Proc) settle() {
	p.call("GET", "/_subrouter/usage-status?refresh=1", nil)
	time.Sleep(150 * time.Millisecond)
}

func (p *Proc) chat(name, model string, headers ...string) *Chat {
	return &Chat{w: p.w, client: &http.Client{Transport: &http.Transport{}, Timeout: 90 * time.Second}, dial: (&net.Dialer{}).DialContext, url: p.doorURL, name: name, model: model, headers: headers}
}

// sr runs a command as a person does and writes what it printed on the tape.
func (p *Proc) sr(args ...string) {
	c := exec.Command(filepath.Join(workFolder, "subrouter"), args...)
	c.Env, c.Dir = p.env, p.home
	out, err := c.CombinedOutput()
	code := 0
	if err != nil {
		code = c.ProcessState.ExitCode()
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight("    "+lines[i], " ")
	}
	p.w.tape.line("$ sr %s   [exit %d]\n%s", strings.Join(args, " "), code, strings.Join(lines, "\n"))
}
