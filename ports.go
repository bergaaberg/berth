//go:build windows

package main

// Published ports. Containers publish on PortIP, in the distro only; berth listens on Windows'
// 127.0.0.1 and ::1 for each of those ports and relays every connection there (wsl.exe running
// socat), so localhost works over IPv4 and IPv6 with WSL's NAT and mirrored networking alike.
// Which ports: the engine's container list, read again whenever a container starts or stops
// (one /events stream, so nothing polls).

import (
	"bufio"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// watchPorts sends the published ports on out: now, and whenever a container starts or stops,
// until stop is closed. Only the newest list waits in out.
func watchPorts(stop <-chan struct{}, out chan []int) {
	send := func(ports []int) {
		select {
		case <-out:
		default:
		}
		out <- ports
	}
	read := func() {
		b, err := engineRead(OwnPipe, "/containers/json", 5*time.Second)
		if err != nil {
			logf("ports: %v", err)
			return
		}
		if ports, err := PublishedPorts(b); err == nil {
			send(ports)
		} else {
			logf("ports: %v", err)
		}
	}
	for {
		if res, f, err := engineGet(OwnPipe, EventsPath, 5*time.Second); err == nil {
			done := make(chan struct{})
			go func() {
				select {
				case <-stop:
				case <-done:
				}
				_ = f.Close()
			}()
			// Read after the stream is open, so a container starting in between isn't missed.
			read()
			events := bufio.NewScanner(res.Body)
			for events.Scan() {
				read()
			}
			close(done)
		}
		select {
		case <-stop:
			return
		case <-time.After(3 * time.Second): // the engine is starting or restarting
		}
	}
}

// portRelays: the Windows listeners, per published port.
type portRelays struct {
	open   map[int][]net.Listener
	inWSL  map[int]*wslListener // ports Windows keeps for WSL: listened on in the distro (wslListenArgs)
	failed map[int]bool         // no address could be had; logged once, tried again when the port comes back
	want   []int
}

func newPortRelays() *portRelays {
	return &portRelays{open: map[int][]net.Listener{}, inWSL: map[int]*wslListener{}, failed: map[int]bool{}}
}

// set relays exactly the ports in want.
func (r *portRelays) set(want []int) {
	r.want = want
	for port, ls := range r.open {
		if !slices.Contains(want, port) {
			for _, l := range ls {
				_ = l.Close()
			}
			delete(r.open, port)
			logf("stopped relaying port %d", port)
		}
	}
	for port, w := range r.inWSL {
		if !slices.Contains(want, port) {
			w.stop()
			delete(r.inWSL, port)
			if r.open[port] == nil {
				logf("stopped relaying port %d", port)
			}
		}
	}
	for port := range r.failed {
		if !slices.Contains(want, port) {
			delete(r.failed, port)
		}
	}
	for _, port := range want {
		if r.open[port] != nil || r.inWSL[port] != nil || r.failed[port] {
			continue
		}
		var ls []net.Listener
		var missed []string
		for _, addr := range PortAddrs {
			l, err := net.Listen("tcp", net.JoinHostPort(addr, strconv.Itoa(port)))
			if err != nil {
				missed = append(missed, addr)
				continue
			}
			ls = append(ls, l)
			go acceptPort(l, port)
		}
		if len(ls) > 0 {
			r.open[port] = ls
		}
		if len(missed) == 0 {
			logf("relaying port %d", port)
			continue
		}
		if !slices.Contains(missed, PortAddrs[0]) {
			logf("relaying port %d on %s only: something on Windows has %s", port, PortAddrs[0], strings.Join(missed, ", "))
			continue
		}
		// No 127.0.0.1 on Windows: most likely a port WSL reserved there (mirrored networking), so
		// listen in the distro, which Windows' 127.0.0.1 reaches.
		if w, err := startWSLListener(port); err == nil {
			r.inWSL[port] = w
			logf("relaying port %d on 127.0.0.1 through WSL: Windows keeps it for WSL, so not on ::1", port)
		} else {
			logf("couldn't relay port %d: something on Windows has it, and WSL: %v", port, err)
			r.failed[port] = len(ls) == 0
		}
	}
}

// ports: the ports relayed now, sorted.
func (r *portRelays) ports() []int {
	ports := []int{}
	for port := range r.open {
		ports = append(ports, port)
	}
	for port := range r.inWSL {
		if r.open[port] == nil {
			ports = append(ports, port)
		}
	}
	slices.Sort(ports)
	return ports
}

// wslPorts: the ports relayed through WSL (on 127.0.0.1 only), sorted.
func (r *portRelays) wslPorts() []int {
	ports := []int{}
	for port := range r.inWSL {
		ports = append(ports, port)
	}
	slices.Sort(ports)
	return ports
}

// reap: WSL listeners that ended on their own. One that ended at once (socat couldn't listen) is
// logged and left until the port comes back; one that ran a while (WSL restarted) starts again.
func (r *portRelays) reap() {
	reaped := false
	for port, w := range r.inWSL {
		select {
		case <-w.done:
		default:
			continue
		}
		delete(r.inWSL, port)
		reaped = true
		if time.Since(w.started) < wslListenSettle {
			logf("couldn't relay port %d through WSL: %s", port, w.why())
			r.failed[port] = r.open[port] == nil
		} else {
			logf("relaying port %d through WSL ended (%s): starting it again", port, w.why())
		}
	}
	if reaped {
		r.set(r.want)
	}
}

// wslListener: wsl.exe running wslListenArgs for one port. Closing its input stops it.
type wslListener struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	stderr  *strings.Builder // read only once done
	started time.Time
	done    chan struct{}
}

// wslListenSettle: a WSL listener that ends sooner than this never listened (socat couldn't bind).
const wslListenSettle = 5 * time.Second

func startWSLListener(port int) (*wslListener, error) {
	cmd := exec.Command("wsl.exe", wslListenArgs(port)...)
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	hide(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	w := &wslListener{cmd: cmd, in: in, stderr: &strings.Builder{}, started: time.Now(), done: make(chan struct{})}
	cmd.Stderr = w.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() { _ = cmd.Wait(); close(w.done) }()
	return w, nil
}

func (w *wslListener) why() string {
	if s := strings.TrimSpace(w.stderr.String()); s != "" {
		return s
	}
	if w.cmd.ProcessState != nil {
		return w.cmd.ProcessState.String()
	}
	return "ended"
}

// stop closes its input, so the distro side ends, and makes sure wsl.exe does too.
func (w *wslListener) stop() {
	_ = w.in.Close()
	select {
	case <-w.done:
	case <-time.After(3 * time.Second):
		_ = w.cmd.Process.Kill()
	}
}

func acceptPort(l net.Listener, port int) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return // closed
		}
		go relayPort(conn, port)
	}
}

// relayPort carries one connection to PortIP:port in the distro and back.
func relayPort(conn net.Conn, port int) {
	defer func() {
		if r := recover(); r != nil {
			logf("port relay: %v", r)
		}
		_ = conn.Close()
	}()
	if !isOn() {
		return
	}
	cmd := exec.Command("wsl.exe", portRelayArgs(port)...)
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	hide(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	if err := cmd.Start(); err != nil {
		logf("port relay: %v", err)
		return
	}
	go func() {
		_, _ = io.Copy(in, conn)
		_ = in.Close() // socat ends shortly after its input does
	}()
	_, _ = io.Copy(conn, out)
	_ = cmd.Wait()
}
