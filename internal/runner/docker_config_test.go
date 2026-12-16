package runner

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewDockerLocalSocketConfiguration(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_API_VERSION", "")
	d, e := NewDocker()
	if e != nil {
		t.Fatal(e)
	}
	defer d.Client.Close()
	if got := d.Client.DaemonHost(); got != "unix:///var/run/docker.sock" {
		t.Fatal("unexpected default", got)
	}
}
func TestNewDockerRejectsNonlocalEndpoints(t *testing.T) {
	for _, host := range []string{"tcp://remote.example:2375", "tcp://127.0.0.1:2375", "https://user:secret@remote.example:2376", "http://remote.example", "ssh://user@remote.example", "npipe:////./pipe/docker_engine", "unix://remote.example/var/run/docker.sock", "unix:relative.sock", "unix:///tmp/docker.sock?secret=value", "unix:///tmp/docker.sock#secret", "tcp://user:%zz@remote.example"} {
		t.Run(host, func(t *testing.T) {
			t.Setenv("DOCKER_HOST", host)
			d, e := NewDocker()
			if d != nil {
				d.Client.Close()
				t.Fatal("nonlocal endpoint accepted")
			}
			if e == nil || !strings.Contains(e.Error(), "local Unix socket") {
				t.Fatal("missing configuration explanation", e)
			}
			for _, s := range []string{host, "secret", "remote.example", "user"} {
				if strings.Contains(e.Error(), s) {
					t.Fatal("endpoint details leaked", e)
				}
			}
		})
	}
}
func TestNewDockerUsesUnixTransport(t *testing.T) {
	socket, listener := testUnixListener(t)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"OSType":"linux"}`))
	}))
	server.Listener = listener
	server.Start()
	defer server.Close()
	t.Setenv("DOCKER_HOST", "unix://"+socket)
	t.Setenv("DOCKER_API_VERSION", "1.53")
	// TLS-specific variables must not cause certificate loading for a Unix socket.
	t.Setenv("DOCKER_TLS_VERIFY", "1")
	t.Setenv("DOCKER_CERT_PATH", "/nonexistent/certs")
	d, e := NewDocker()
	if e != nil {
		t.Fatal(e)
	}
	defer d.Client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if e = d.Health(ctx); e != nil {
		t.Fatal("Unix socket connection failed", e)
	}
}

func TestDockerInventoryRejectsIncompleteVolumeList(t *testing.T) {
	socket, listener := testUnixListener(t)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[]`))
		case strings.HasSuffix(r.URL.Path, "/volumes"):
			_, _ = w.Write([]byte(`{"Volumes":[],"Warnings":["secret plugin endpoint unavailable"]}`))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	server.Listener = listener
	server.Start()
	defer server.Close()
	t.Setenv("DOCKER_HOST", "unix://"+socket)
	t.Setenv("DOCKER_API_VERSION", "1.53")
	d, e := NewDocker()
	if e != nil {
		t.Fatal(e)
	}
	defer d.Client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, e = d.Inventory(ctx, "instance")
	if e == nil || !strings.Contains(e.Error(), "incomplete") {
		t.Fatal("partial inventory accepted", e)
	}
	if strings.Contains(e.Error(), "secret") {
		t.Fatal("warning details leaked", e)
	}
}

func testUnixListener(t *testing.T) (string, net.Listener) {
	t.Helper()
	// t.TempDir includes the test name and can exceed sockaddr_un's path limit
	// on macOS. A short directory remains isolated and is removed by the test.
	dir, e := os.MkdirTemp("", "cr-socket-")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "d.sock")
	listener, e := net.Listen("unix", socket)
	if e != nil {
		t.Fatal(e)
	}
	return socket, listener
}
