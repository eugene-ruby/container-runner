package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeEngine struct {
	mu                           sync.Mutex
	resources                    map[string]Observed
	createFailure, removeFailure string
	failAfterCreate              bool
	healthError                  error
	mutations                    int
}

func newFake() *fakeEngine                         { return &fakeEngine{resources: map[string]Observed{}} }
func (f *fakeEngine) Health(context.Context) error { return f.healthError }
func (f *fakeEngine) Inspect(_ context.Context, k, n string) (Observed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.resources[k+"/"+n]
	if !ok {
		return Observed{}, ErrMissing
	}
	if v.Runtime != nil {
		copy := *v.Runtime
		v.Runtime = &copy
	}
	return v, nil
}
func (f *fakeEngine) Inventory(_ context.Context, instance string) ([]OwnedResource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []OwnedResource{}
	for k, v := range f.resources {
		if v.Labels[labelPrefix+"instance"] != instance {
			continue
		}
		for i := range k {
			if k[i] == '/' {
				out = append(out, OwnedResource{k[:i], k[i+1:], v.Labels})
				break
			}
		}
	}
	return out, nil
}
func (f *fakeEngine) create(k, n string, l map[string]string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutations++
	if f.createFailure == k && !f.failAfterCreate {
		return "", fmt.Errorf("injected create failure")
	}
	v := Observed{ID: n, Labels: l}
	if k == "container" {
		v.Runtime = &Runtime{Status: "created"}
	}
	f.resources[k+"/"+n] = v
	if f.createFailure == k {
		return "", fmt.Errorf("crash after Docker create")
	}
	return n, nil
}
func (f *fakeEngine) CreateNetwork(_ context.Context, n string, l map[string]string) (string, error) {
	return f.create("network", n, l)
}
func (f *fakeEngine) CreateVolume(_ context.Context, n string, l map[string]string) (string, error) {
	return f.create("volume", n, l)
}
func (f *fakeEngine) CreateContainer(_ context.Context, n string, _ ContainerInput, _ string, _ map[string]string, l map[string]string) (string, error) {
	return f.create("container", n, l)
}
func (f *fakeEngine) Start(_ context.Context, id string) error { return f.change(id, true) }
func (f *fakeEngine) Stop(_ context.Context, id string) error  { return f.change(id, false) }
func (f *fakeEngine) change(id string, running bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutations++
	v, ok := f.resources["container/"+id]
	if !ok {
		return ErrMissing
	}
	status := "exited"
	if running {
		status = "running"
	}
	v.Runtime = &Runtime{Running: running, Status: status}
	f.resources["container/"+id] = v
	return nil
}
func (f *fakeEngine) Remove(_ context.Context, k, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutations++
	if id == f.removeFailure {
		return fmt.Errorf("injected removal failure")
	}
	delete(f.resources, k+"/"+id)
	return nil
}
func (f *fakeEngine) Logs(context.Context, string, int) (Logs, error) {
	return Logs{Stdout: "test output"}, nil
}
func setup(t *testing.T) (*Service, *fakeEngine) {
	t.Helper()
	s, e := OpenStore(filepath.Join(t.TempDir(), "runner.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.DB.Close() })
	f := newFake()
	return NewService(s, f), f
}
func mustJob(t *testing.T, s *Service, volumes ...string) Job {
	t.Helper()
	in := JobInput{PublicID: uuid.NewString()}
	for _, name := range volumes {
		in.Volumes = append(in.Volumes, VolumeInput{name})
	}
	j, e := s.CreateJob(context.Background(), in)
	if e != nil {
		t.Fatal(e)
	}
	return j
}
func mustContainer(t *testing.T, s *Service, j Job, name string, ports ...PortInput) Container {
	t.Helper()
	c, e := s.CreateContainer(context.Background(), j.PublicID, ContainerInput{Name: name, Image: "local:test", Ports: ports})
	if e != nil {
		t.Fatal(e)
	}
	return c
}
func faultStatus(t *testing.T, e error, status int) {
	t.Helper()
	var f *Fault
	if !errors.As(e, &f) || f.Status != status {
		t.Fatalf("want status %d, got %v", status, e)
	}
}
func TestJobLifecycleAndAudit(t *testing.T) {
	ctx := context.Background()
	s, f := setup(t)
	j := mustJob(t, s, "workspace")
	if j.Status != "active" || len(j.Containers) != 0 || len(j.Volumes) != 1 {
		t.Fatalf("unexpected job %+v", j)
	}
	_, e := s.CreateJob(ctx, JobInput{PublicID: j.PublicID})
	faultStatus(t, e, 409)
	c := mustContainer(t, s, j, "worker", PortInput{8080, 4101})
	if c.Runtime.Running {
		t.Fatal("create started the process")
	}
	for _, action := range []string{"start", "start", "stop", "stop", "start"} {
		if _, e = s.ChangeContainer(ctx, j.PublicID, c.Name, action); e != nil {
			t.Fatal(e)
		}
	}
	j2 := mustJob(t, s)
	_, e = s.CreateContainer(ctx, j2.PublicID, ContainerInput{Name: "conflict", Image: "local", Ports: []PortInput{{8080, 4101}}})
	faultStatus(t, e, 409)
	if e = s.DeleteJob(ctx, j.PublicID); e != nil {
		t.Fatal(e)
	}
	if e = s.DeleteJob(ctx, j.PublicID); e != nil {
		t.Fatal(e)
	}
	audit, e := s.Get(ctx, j.PublicID)
	if e != nil {
		t.Fatal(e)
	}
	if audit.Status != "deleted" || audit.DeletedAt == nil || audit.Containers[0].DeletedAt == nil || audit.Network.Observation != "deleted" {
		t.Fatalf("missing audit %+v", audit)
	}
	mustContainer(t, s, j2, "reuse", PortInput{8080, 4101})
	_, e = s.CreateContainer(ctx, j2.PublicID, ContainerInput{Name: "reuse", Image: "different"})
	faultStatus(t, e, 409)
	if len(f.resources) != 2 {
		t.Fatalf("foreign Job resources changed: %+v", f.resources)
	}
}
func TestCrashAndPartialCleanup(t *testing.T) {
	ctx := context.Background()
	s, f := setup(t)
	f.createFailure = "volume"
	f.failAfterCreate = true
	id := uuid.NewString()
	_, e := s.CreateJob(ctx, JobInput{PublicID: id, Volumes: []VolumeInput{{"workspace"}}})
	if e == nil {
		t.Fatal("expected create failure")
	}
	before := f.mutations
	if e = s.Reconcile(ctx); e != nil {
		t.Fatal(e)
	}
	if before != f.mutations {
		t.Fatal("reconciliation mutated Docker")
	}
	j, e := s.Get(ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	if j.Status != "creating" || j.Volumes[0].Observation != "present" {
		t.Fatalf("crash resource not found %+v", j)
	}
	f.removeFailure = j.Network.PhysicalName
	if e = s.DeleteJob(ctx, id); e == nil {
		t.Fatal("expected partial cleanup failure")
	}
	j, e = s.Get(ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	if j.Status != "deleting" || j.DeletedAt != nil {
		t.Fatal("partial Job marked deleted")
	}
	f.removeFailure = ""
	if e = s.DeleteJob(ctx, id); e != nil {
		t.Fatal(e)
	}
	if len(f.resources) != 0 {
		t.Fatal("resources leaked")
	}
}
func TestContainerCrashKeepsReservationUntilCleanup(t *testing.T) {
	ctx := context.Background()
	s, f := setup(t)
	j := mustJob(t, s)
	f.createFailure = "container"
	f.failAfterCreate = true
	_, e := s.CreateContainer(ctx, j.PublicID, ContainerInput{Name: "crash", Image: "local", Ports: []PortInput{{80, 4101}}})
	if e == nil {
		t.Fatal("expected crash")
	}
	j2 := mustJob(t, s)
	_, e = s.CreateContainer(ctx, j2.PublicID, ContainerInput{Name: "other", Image: "local", Ports: []PortInput{{80, 4101}}})
	faultStatus(t, e, 409)
	state, e := s.Get(ctx, j.PublicID)
	if e != nil {
		t.Fatal(e)
	}
	c := state.Containers[0]
	f.removeFailure = c.PhysicalName
	if e = s.DeleteContainer(ctx, j.PublicID, c.Name); e == nil {
		t.Fatal("expected failed delete")
	}
	var count int
	if e = s.Store.DB.QueryRow("SELECT count(*) FROM port_allocations").Scan(&count); e != nil {
		t.Fatal(e)
	}
	if count != 1 {
		t.Fatal("port prematurely released")
	}
	f.removeFailure = ""
	if e = s.DeleteContainer(ctx, j.PublicID, c.Name); e != nil {
		t.Fatal(e)
	}
	if e = s.DeleteContainer(ctx, j.PublicID, c.Name); e != nil {
		t.Fatal(e)
	}
	f.createFailure = ""
	mustContainer(t, s, j2, "other", PortInput{80, 4101})
}
func TestOwnershipIsolationAndMissingResource(t *testing.T) {
	ctx := context.Background()
	s, f := setup(t)
	j := mustJob(t, s, "workspace")
	c := mustContainer(t, s, j, "worker")
	v := f.resources["container/"+c.PhysicalName]
	v.Labels = map[string]string{"foreign": "true"}
	f.resources["container/"+c.PhysicalName] = v
	if e := s.DeleteJob(ctx, j.PublicID); !errors.Is(e, ErrOwnership) {
		t.Fatalf("want ownership error, got %v", e)
	}
	if _, ok := f.resources["container/"+c.PhysicalName]; !ok {
		t.Fatal("foreign resource removed")
	}
	if _, ok := f.resources["volume/"+j.Volumes[0].PhysicalName]; !ok {
		t.Fatal("cleanup proceeded past foreign container")
	}
	delete(f.resources, "container/"+c.PhysicalName)
	before := f.mutations
	if e := s.Reconcile(ctx); e != nil {
		t.Fatal(e)
	}
	if before != f.mutations {
		t.Fatal("automatic recovery")
	}
	state, e := s.Get(ctx, j.PublicID)
	if e != nil {
		t.Fatal(e)
	}
	if state.Containers[0].Observation != "missing" {
		t.Fatal("missing resource not reported")
	}
	if e = s.DeleteJob(ctx, j.PublicID); e != nil {
		t.Fatal(e)
	}
}
func TestUnregisteredResourcesPreventSuccessfulCleanup(t *testing.T) {
	ctx := context.Background()
	s, f := setup(t)
	j := mustJob(t, s)
	r := Resource{Kind: "volume", Name: "unexpected", PhysicalName: physical()}
	f.create("volume", r.PhysicalName, s.labels(j, r))
	if e := s.Reconcile(ctx); e != nil {
		t.Fatal(e)
	}
	state, e := s.Get(ctx, j.PublicID)
	if e != nil || len(state.Discrepancies) == 0 {
		t.Fatalf("missing finding: %v", e)
	}
	e = s.DeleteJob(ctx, j.PublicID)
	faultStatus(t, e, 409)
	if _, ok := f.resources["volume/"+r.PhysicalName]; !ok {
		t.Fatal("unregistered resource deleted")
	}
	delete(f.resources, "volume/"+r.PhysicalName)
	if e = s.DeleteJob(ctx, j.PublicID); e != nil {
		t.Fatal(e)
	}
}
func TestConcurrentReservationsAndLifecycle(t *testing.T) {
	ctx := context.Background()
	s, _ := setup(t)
	a, b := mustJob(t, s), mustJob(t, s)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, j := range []Job{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, e := s.CreateContainer(ctx, j.PublicID, ContainerInput{Name: "worker", Image: "local", Ports: []PortInput{{80, 4101}}})
			errs <- e
		}()
	}
	wg.Wait()
	close(errs)
	success, conflicts := 0, 0
	for e := range errs {
		if e == nil {
			success++
		} else {
			faultStatus(t, e, 409)
			conflicts++
		}
	}
	if success != 1 || conflicts != 1 {
		t.Fatalf("success %d conflicts %d", success, conflicts)
	}
	c := mustContainer(t, s, a, "racer")
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%3 == 0 {
				_ = s.DeleteContainer(ctx, a.PublicID, c.Name)
			} else {
				_, _ = s.ChangeContainer(ctx, a.PublicID, c.Name, "start")
			}
		}(i)
	}
	wg.Wait()
	if e := s.DeleteJob(ctx, a.PublicID); e != nil {
		t.Fatal(e)
	}
}
func TestRetentionAndPersistence(t *testing.T) {
	ctx := context.Background()
	s, _ := setup(t)
	active := mustJob(t, s)
	deleted := mustJob(t, s)
	partial := mustJob(t, s)
	if e := s.DeleteJob(ctx, deleted.PublicID); e != nil {
		t.Fatal(e)
	}
	old := time.Now().UTC().AddDate(0, 0, -31).Format(time.RFC3339Nano)
	if _, e := s.Store.DB.Exec("UPDATE jobs SET deleted_at=? WHERE public_id IN (?,?)", old, deleted.PublicID, partial.PublicID); e != nil {
		t.Fatal(e)
	}
	if e := s.Store.status(ctx, partial, "deleting"); e != nil {
		t.Fatal(e)
	}
	if e := s.Retain(ctx, 30); e != nil {
		t.Fatal(e)
	}
	_, e := s.Store.job(ctx, deleted.PublicID)
	faultStatus(t, e, 404)
	for _, id := range []string{active.PublicID, partial.PublicID} {
		if _, e = s.Store.job(ctx, id); e != nil {
			t.Fatal("retention removed live Job", e)
		}
	}
	path := filepath.Join(t.TempDir(), "reopen.db")
	first, e := OpenStore(path)
	if e != nil {
		t.Fatal(e)
	}
	instance := first.Instance
	first.DB.Close()
	second, e := OpenStore(path)
	if e != nil {
		t.Fatal(e)
	}
	defer second.DB.Close()
	if second.Instance != instance {
		t.Fatal("instance identity lost")
	}
	var fk int
	if e = second.DB.QueryRow("PRAGMA foreign_keys").Scan(&fk); e != nil || fk != 1 {
		t.Fatal("FK disabled", e)
	}
	if _, e = second.DB.Exec("INSERT INTO volumes(job_id,name,physical_name) VALUES(999,'bad','bad')"); e == nil {
		t.Fatal("invalid FK accepted")
	}
}
func TestMountIsolation(t *testing.T) {
	s, _ := setup(t)
	j := mustJob(t, s)
	_ = mustJob(t, s, "workspace")
	_, e := s.CreateContainer(context.Background(), j.PublicID, ContainerInput{Name: "worker", Image: "local", Volumes: []MountInput{{Name: "workspace", Target: "/workspace"}}})
	faultStatus(t, e, 400)
}
