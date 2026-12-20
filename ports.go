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
	failed map[int]bool // no address could be had; logged once, tried again when the port comes back
}

func newPortRelays() *portRelays {
	return &portRelays{open: map[int][]net.Listener{}, failed: map[int]bool{}}
}

// set relays exactly the ports in want.
func (r *portRelays) set(want []int) {
	for port, ls := range r.open {
		if !slices.Contains(want, port) {
			for _, l := range ls {
				_ = l.Close()
			}
			delete(r.open, port)
			logf("stopped relaying port %d", port)
		}
	}
	for port := range r.failed {
		if !slices.Contains(want, port) {
			delete(r.failed, port)
		}
	}
	for _, port := range want {
		if r.open[port] != nil || r.failed[port] {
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
		if len(missed) > 0 {
			logf("couldn't relay port %d on %s: something on Windows has it", port, strings.Join(missed, ", "))
		}
		if len(ls) == 0 {
			r.failed[port] = true
			continue
		}
		r.open[port] = ls
		logf("relaying port %d", port)
	}
}

// ports: the ports relayed now, sorted.
func (r *portRelays) ports() []int {
	ports := []int{}
	for port := range r.open {
		ports = append(ports, port)
	}
	slices.Sort(ports)
	return ports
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
