package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/eugene-ruby/container-runner/internal/runner"
)

func TestNativeProcess(t *testing.T) {
	if os.Getenv("RUNNER_PROCESS_HELPER") == "1" {
		if e := run(); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(42)
		}
		os.Exit(0)
	}
	if runtime.GOOS != "linux" || os.Getenv("RUN_DOCKER_TESTS") != "1" {
		t.Skip("native Linux and RUN_DOCKER_TESTS=1 required")
	}
	// Do not interfere with an operator's running service. CI and the native test
	// image have an isolated lock directory; an existing host lock skips this test.
	probe, e := runner.AcquireLock(runner.LockPath)
	if e != nil {
		t.Skip("fixed lock unavailable; an existing Runner may be running")
	}
	probe.Close()
	newPort := func() string {
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		p := fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
		l.Close()
		return p
	}
	type process struct {
		cmd    *exec.Cmd
		output *bytes.Buffer
		done   chan error
	}
	start := func(port, db string, env ...string) *process {
		p := &process{output: &bytes.Buffer{}, done: make(chan error, 1)}
		p.cmd = exec.Command(os.Args[0], "-test.run=^TestNativeProcess$")
		p.cmd.Env = append(os.Environ(), "RUNNER_PROCESS_HELPER=1", "API_KEY=test-process-token", "HTTP_PORT="+port, "DATABASE_PATH="+db)
		p.cmd.Env = append(p.cmd.Env, env...)
		p.cmd.Stdout = p.output
		p.cmd.Stderr = p.output
		if e := p.cmd.Start(); e != nil {
			t.Fatal(e)
		}
		go func() { p.done <- p.cmd.Wait() }()
		t.Cleanup(func() { _ = p.cmd.Process.Kill() })
		return p
	}
	waitReady := func(p *process, port string) {
		deadline := time.Now().Add(20 * time.Second)
		client := &http.Client{Timeout: time.Second}
		for time.Now().Before(deadline) {
			select {
			case e := <-p.done:
				t.Fatalf("Runner exited before ready: %v: %s", e, p.output.String())
			default:
			}
			r, e := client.Get("http://127.0.0.1:" + port + "/health")
			if e == nil {
				io.Copy(io.Discard, r.Body)
				r.Body.Close()
				if r.StatusCode == 200 {
					return
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("Runner did not become ready")
	}
	stop := func(p *process) {
		if e := p.cmd.Process.Signal(syscall.SIGTERM); e != nil {
			t.Fatal(e)
		}
		select {
		case e := <-p.done:
			if e != nil {
				t.Fatalf("Runner shutdown: %v: %s", e, p.output.String())
			}
		case <-time.After(25 * time.Second):
			t.Fatal("Runner did not stop")
		}
	}
	firstPort := newPort()
	first := start(firstPort, filepath.Join(t.TempDir(), "first.db"))
	waitReady(first, firstPort)
	// Verify actual HTTP bind does not accept a connection to this machine's
	// non-loopback address (in a container this is the bridge interface).
	addrs, _ := net.InterfaceAddrs()
	for _, addr := range addrs {
		network, ok := addr.(*net.IPNet)
		if !ok || network.IP.IsLoopback() || network.IP.To4() == nil {
			continue
		}
		c, e := net.DialTimeout("tcp4", net.JoinHostPort(network.IP.String(), firstPort), time.Second)
		if e == nil {
			c.Close()
			t.Fatal("HTTP unexpectedly bound outside loopback")
		}
	}
	secondDB := filepath.Join(t.TempDir(), "second.db")
	second := start(newPort(), secondDB)
	select {
	case e := <-second.done:
		if e == nil || !strings.Contains(second.output.String(), "singleton lock") {
			t.Fatalf("second Runner did not fail on lock: %v %s", e, second.output.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second Runner did not fail promptly")
	}
	if _, e = os.Stat(secondDB); !os.IsNotExist(e) {
		t.Fatal("second Runner opened its database before acquiring lock")
	}
	stop(first)
	thirdPort := newPort()
	third := start(thirdPort, filepath.Join(t.TempDir(), "third.db"))
	waitReady(third, thirdPort)
	stop(third)
	// The native executable must reject a remote endpoint at startup, reporting
	// only the configuration rule rather than the supplied credentials or URL.
	remoteHost := "tcp://user:startup-secret@remote.example.invalid:2375"
	remote := start(newPort(), filepath.Join(t.TempDir(), "remote.db"), "DOCKER_HOST="+remoteHost)
	select {
	case e := <-remote.done:
		output := remote.output.String()
		if e == nil || !strings.Contains(output, "local Unix socket") {
			t.Fatalf("remote Engine not rejected clearly: %v %s", e, output)
		}
		if strings.Contains(output, "startup-secret") || strings.Contains(output, remoteHost) {
			t.Fatal("Docker endpoint leaked in startup error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("remote endpoint not rejected promptly")
	}
}
