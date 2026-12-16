package runner

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func integration(t *testing.T) (*Service, *Docker, string) {
	t.Helper()
	if os.Getenv("RUN_DOCKER_TESTS") != "1" {
		t.Skip("set RUN_DOCKER_TESTS=1 and prepare the local fixture image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	d, e := NewDocker()
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { d.Client.Close() })
	if e = d.Health(ctx); e != nil {
		t.Fatal(e)
	}
	image := os.Getenv("RUNNER_TEST_IMAGE")
	if image == "" {
		image = "container-runner-fixture:local"
	}
	if _, e = d.Client.ImageInspect(ctx, image); e != nil {
		t.Fatalf("prepare local fixture image: %v", e)
	}
	store, e := OpenStore(filepath.Join(t.TempDir(), "runner.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { store.DB.Close() })
	s := NewService(store, d)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		ids, e := store.ids(ctx, "", 2147483647, 0)
		if e != nil {
			t.Error(e)
			return
		}
		for _, id := range ids {
			if e = s.DeleteJob(ctx, id); e != nil {
				t.Error("integration cleanup", e)
			}
		}
	})
	return s, d, image
}
func waitExit(t *testing.T, s *Service, id, name string, code int) Container {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for {
		c, e := s.GetContainer(ctx, id, name)
		if e != nil {
			t.Fatal(e)
		}
		if c.Runtime != nil && c.Runtime.Status == "exited" {
			if c.Runtime.ExitCode != code {
				t.Fatalf("exit code %d, want %d", c.Runtime.ExitCode, code)
			}
			return c
		}
		select {
		case <-ctx.Done():
			t.Fatal("container did not exit")
		case <-time.After(50 * time.Millisecond):
		}
	}
}
func createIntegrationContainer(t *testing.T, s *Service, j Job, in ContainerInput) Container {
	t.Helper()
	c, e := s.CreateContainer(context.Background(), j.PublicID, in)
	if e != nil {
		t.Fatal(e)
	}
	if c.Runtime == nil || c.Runtime.Status != "created" {
		t.Fatal("create unexpectedly ran container", c.Runtime)
	}
	return c
}
func TestDockerEndToEnd(t *testing.T) {
	s, d, image := integration(t)
	ctx := context.Background()
	j := mustJob(t, s, "workspace")
	other := mustJob(t, s, "foreign")
	mounts := []MountInput{{Name: "workspace", Target: "/workspace"}}
	run := func(name string, args []string, code int) Container {
		c := createIntegrationContainer(t, s, j, ContainerInput{Name: name, Image: image, Command: args, Volumes: mounts, Env: map[string]string{"PASSWORD": "integration-secret"}})
		if _, e := s.ChangeContainer(ctx, j.PublicID, name, "start"); e != nil {
			t.Fatal(e)
		}
		waitExit(t, s, j.PublicID, name, code)
		return c
	}
	writer := run("write", []string{"write", "/workspace/data", "shared-content"}, 0)
	run("read", []string{"read", "/workspace/data"}, 0)
	run("failed", []string{"fail"}, 7)
	logs, e := s.ContainerLogs(ctx, j.PublicID, "read", 100)
	if e != nil || !strings.Contains(logs.Stdout, "shared-content") {
		t.Fatal(logs, e)
	}
	state, e := s.Get(ctx, j.PublicID)
	if e != nil || state.Status != "active" {
		t.Fatal("one-shot changed Job", state.Status, e)
	}
	port := 44000 + int(time.Now().UnixNano()%1000)
	c := createIntegrationContainer(t, s, j, ContainerInput{Name: "server", Image: image, Command: []string{"serve"}, Ports: []PortInput{{8080, port}}, Volumes: mounts})
	if _, e = s.ChangeContainer(ctx, j.PublicID, c.Name, "start"); e != nil {
		t.Fatal(e)
	}
	inspect, e := d.Client.ContainerInspect(ctx, c.DockerID, client.ContainerInspectOptions{})
	if e != nil {
		t.Fatal(e)
	}
	hc := inspect.Container.HostConfig
	if hc.Privileged || hc.RestartPolicy.Name != "no" || hc.AutoRemove || len(hc.Binds) > 0 || len(hc.CapAdd) > 0 || len(hc.Devices) > 0 || hc.NetworkMode == "host" || hc.PidMode == "host" {
		t.Fatalf("unsafe config %+v", hc)
	}
	if len(inspect.Container.NetworkSettings.Networks) != 1 {
		t.Fatal("unexpected network")
	}
	bindings := 0
	for _, ps := range hc.PortBindings {
		for _, p := range ps {
			bindings++
			if p.HostIP.String() != "127.0.0.1" || p.HostPort != fmt.Sprint(port) {
				t.Fatal("incorrect port binding", p)
			}
		}
	}
	if bindings != 1 {
		t.Fatal("missing bind")
	}
	// A test-only probe container shares the daemon host network, so this
	// checks real packets on the Engine host even when tests run on macOS.
	probe, e := d.Client.ContainerCreate(ctx, client.ContainerCreateOptions{Name: physical(), Config: &container.Config{Image: image, Cmd: []string{"probe", fmt.Sprint(port)}}, HostConfig: &container.HostConfig{NetworkMode: "host", RestartPolicy: container.RestartPolicy{Name: "no"}}})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if _, e := d.Client.ContainerRemove(context.Background(), probe.ID, client.ContainerRemoveOptions{Force: true}); e != nil {
			t.Error(e)
		}
	})
	if _, e = d.Client.ContainerStart(ctx, probe.ID, client.ContainerStartOptions{}); e != nil {
		t.Fatal(e)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		result, e := d.Client.ContainerInspect(ctx, probe.ID, client.ContainerInspectOptions{})
		if e != nil {
			t.Fatal(e)
		}
		if result.Container.State.Status == "exited" {
			if result.Container.State.ExitCode != 0 {
				t.Fatal("real loopback TCP probe failed")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("loopback probe timed out")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, e = s.ChangeContainer(ctx, j.PublicID, c.Name, "stop"); e != nil {
		t.Fatal(e)
	}
	if _, e = s.ChangeContainer(ctx, j.PublicID, c.Name, "stop"); e != nil {
		t.Fatal(e)
	}
	_, e = s.CreateContainer(ctx, other.PublicID, ContainerInput{Name: "collision", Image: image, Ports: []PortInput{{8080, port}}})
	faultStatus(t, e, 409)
	run("recovery", []string{"write", "/workspace/data", "recovered"}, 0)
	if _, e = s.ChangeContainer(ctx, j.PublicID, c.Name, "start"); e != nil {
		t.Fatal(e)
	}
	// Re-open the SQLite file to model process restart. No Docker mutations are
	// allowed during reconciliation; compare exact container state afterwards.
	var path string
	if e = s.Store.DB.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); e != nil {
		t.Fatal(e)
	}
	reopened, e := OpenStore(path)
	if e != nil {
		t.Fatal(e)
	}
	defer reopened.DB.Close()
	restarted := NewService(reopened, d)
	if e = restarted.Reconcile(ctx); e != nil {
		t.Fatal(e)
	}
	state, e = restarted.Get(ctx, j.PublicID)
	if e != nil {
		t.Fatal(e)
	}
	server, e := containerByName(state, c.Name)
	if e != nil || server.Runtime == nil || !server.Runtime.Running {
		t.Fatal("restart changed running state", e)
	}
	// Simulate manual resource loss: observe it, never recreate it.
	if _, e = d.Client.ContainerRemove(ctx, writer.DockerID, client.ContainerRemoveOptions{Force: true}); e != nil {
		t.Fatal(e)
	}
	if e = restarted.Reconcile(ctx); e != nil {
		t.Fatal(e)
	}
	missing, e := restarted.GetContainer(ctx, j.PublicID, writer.Name)
	if e != nil || missing.Observation != "missing" {
		t.Fatal(missing, e)
	}
	h := NewAPI(s, "key", slog.New(slog.NewTextHandler(io.Discard, nil)))
	response := apiRequest(h, "GET", "/v1/jobs/"+j.PublicID, "", "key")
	if response.Code != 200 || strings.Contains(response.Body.String(), "integration-secret") {
		t.Fatal("API metadata leaked ENV", response.Body.String())
	}
	if e = s.DeleteJob(ctx, j.PublicID); e != nil {
		t.Fatal(e)
	}
	if e = s.DeleteJob(ctx, j.PublicID); e != nil {
		t.Fatal(e)
	}
	audit, e := s.Get(ctx, j.PublicID)
	if e != nil || audit.Status != "deleted" || len(audit.Containers) != 5 {
		t.Fatal("missing audit", audit, e)
	}
	if _, e = s.Get(ctx, other.PublicID); e != nil {
		t.Fatal("other Job affected", e)
	}
	createIntegrationContainer(t, s, other, ContainerInput{Name: "reuse", Image: image, Command: []string{"serve"}, Ports: []PortInput{{8080, port}}})
}
func TestDockerLocalImageOnly(t *testing.T) {
	s, _, _ := integration(t)
	j := mustJob(t, s)
	_, e := s.CreateContainer(context.Background(), j.PublicID, ContainerInput{Name: "missing", Image: "container-runner-missing-" + uuid.NewString() + ":test"})
	faultStatus(t, e, 422)
	state, e := s.Get(context.Background(), j.PublicID)
	if e != nil || len(state.Containers) != 1 || state.Containers[0].Observation != "missing" {
		t.Fatal(state, e)
	}
}
func TestDockerPortConflictFromAnotherOwner(t *testing.T) {
	s, d, image := integration(t)
	ctx := context.Background()
	port := 45000 + int(time.Now().UnixNano()%1000)
	// The second database models an independently managed external Docker workload.
	otherStore, e := OpenStore(filepath.Join(t.TempDir(), "other.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer otherStore.DB.Close()
	other := NewService(otherStore, d)
	j2 := mustJob(t, other)
	defer func() {
		if e := other.DeleteJob(ctx, j2.PublicID); e != nil {
			t.Error(e)
		}
	}()
	external := createIntegrationContainer(t, other, j2, ContainerInput{Name: "external", Image: image, Command: []string{"serve"}, Ports: []PortInput{{8080, port}}})
	if _, e = other.ChangeContainer(ctx, j2.PublicID, external.Name, "start"); e != nil {
		t.Fatal(e)
	}
	j := mustJob(t, s)
	c := createIntegrationContainer(t, s, j, ContainerInput{Name: "conflict", Image: image, Command: []string{"serve"}, Ports: []PortInput{{8080, port}}})
	if _, e = s.ChangeContainer(ctx, j.PublicID, c.Name, "start"); e == nil {
		t.Fatal("externally occupied port unexpectedly started")
	}
	state, e := s.GetContainer(ctx, j.PublicID, c.Name)
	if e != nil || state.Ports[0].HostPort != port {
		t.Fatal("port was replaced", e)
	}
	if e = s.DeleteJob(ctx, j.PublicID); e != nil {
		t.Fatal(e)
	}
	externalState, e := other.GetContainer(ctx, j2.PublicID, external.Name)
	if e != nil || !externalState.Runtime.Running {
		t.Fatal("foreign workload changed", e)
	}
}
func TestDockerHealthThroughHTTP(t *testing.T) {
	s, _, _ := integration(t)
	h := httptest.NewServer(NewAPI(s, "key", slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer h.Close()
	r, e := http.Get(h.URL + "/health")
	if e != nil {
		t.Fatal(e)
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatal(r.StatusCode)
	}
}

func TestDockerImageDefaultsAndDeclaredVolumes(t *testing.T) {
	s, _, image := integration(t)
	ctx := context.Background()
	j := mustJob(t, s, "workspace")
	c := createIntegrationContainer(t, s, j, ContainerInput{Name: "defaults", Image: image})
	if _, e := s.ChangeContainer(ctx, j.PublicID, c.Name, "start"); e != nil {
		t.Fatal(e)
	}
	waitExit(t, s, j.PublicID, c.Name, 7)
	volumeImage := os.Getenv("RUNNER_TEST_VOLUME_IMAGE")
	if volumeImage == "" {
		volumeImage = "container-runner-fixture-volume:local"
	}
	_, e := s.CreateContainer(ctx, j.PublicID, ContainerInput{Name: "unmapped", Image: volumeImage})
	faultStatus(t, e, 422)
	c = createIntegrationContainer(t, s, j, ContainerInput{Name: "mapped", Image: volumeImage, Entrypoint: []string{"/fixture", "write"}, Command: []string{"/declared/data", "value"}, Volumes: []MountInput{{Name: "workspace", Target: "/declared"}}})
	if _, e = s.ChangeContainer(ctx, j.PublicID, c.Name, "start"); e != nil {
		t.Fatal(e)
	}
	waitExit(t, s, j.PublicID, c.Name, 0)
	c = createIntegrationContainer(t, s, j, ContainerInput{Name: "readonly", Image: volumeImage, Command: []string{"write", "/declared/data", "changed"}, Volumes: []MountInput{{Name: "workspace", Target: "/declared", ReadOnly: true}}})
	if _, e = s.ChangeContainer(ctx, j.PublicID, c.Name, "start"); e != nil {
		t.Fatal(e)
	}
	waitExit(t, s, j.PublicID, c.Name, 2)
}

func TestDockerRetentionRechecksCurrentResources(t *testing.T) {
	s, d, image := integration(t)
	ctx := context.Background()
	j := mustJob(t, s, "workspace")
	createIntegrationContainer(t, s, j, ContainerInput{Name: "worker", Image: image})
	if e := s.DeleteJob(ctx, j.PublicID); e != nil {
		t.Fatal(e)
	}
	old := time.Now().UTC().AddDate(0, 0, -31).Format(time.RFC3339Nano)
	if _, e := s.Store.DB.Exec("UPDATE jobs SET deleted_at=? WHERE id=?", old, j.ID); e != nil {
		t.Fatal(e)
	}
	j, e := s.Store.job(ctx, j.PublicID)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.DeleteJob(ctx, j.PublicID); e != nil {
		t.Fatal(e)
	}
	assertDeletionHistory(t, s.Store, j)
	registered := j.Volumes[0].Resource
	if _, e = d.CreateVolume(ctx, registered.PhysicalName, s.labels(j, registered)); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = d.Remove(context.Background(), "volume", registered.PhysicalName) })
	if e = s.Retain(ctx, 30); e != nil {
		t.Fatal(e)
	}
	assertDeletionHistory(t, s.Store, j)
	if _, e = s.inspect(ctx, j, registered); e != nil {
		t.Fatal("retention changed registered volume", e)
	}
	if e = d.Remove(ctx, "volume", registered.PhysicalName); e != nil {
		t.Fatal(e)
	}
	orphan := Resource{Kind: "volume", Name: "orphan", PhysicalName: physical()}
	if _, e = d.CreateVolume(ctx, orphan.PhysicalName, s.labels(j, orphan)); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = d.Remove(context.Background(), "volume", orphan.PhysicalName) })
	if e = s.Retain(ctx, 30); e != nil {
		t.Fatal(e)
	}
	assertDeletionHistory(t, s.Store, j)
	if _, e = d.Inspect(ctx, "volume", orphan.PhysicalName); e != nil {
		t.Fatal("retention changed unregistered volume", e)
	}
	if e = s.Reconcile(ctx); e != nil {
		t.Fatal(e)
	}
	if e = d.Remove(ctx, "volume", orphan.PhysicalName); e != nil {
		t.Fatal(e)
	}
	if e = s.Retain(ctx, 30); e != nil {
		t.Fatal(e)
	}
	_, e = s.Store.job(ctx, j.PublicID)
	faultStatus(t, e, 404)
}
