package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"
)

// Override only reads so failures and interruptions can be placed after the
// original successful cleanup. All Docker mutations still hit the counted fake.
type readOverrideEngine struct {
	Engine
	inspect   func(context.Context, string, string) (Observed, error)
	inventory func(context.Context, string) ([]OwnedResource, error)
}

func (e readOverrideEngine) Inspect(ctx context.Context, kind, name string) (Observed, error) {
	if e.inspect != nil {
		return e.inspect(ctx, kind, name)
	}
	return e.Engine.Inspect(ctx, kind, name)
}
func (e readOverrideEngine) Inventory(ctx context.Context, instance string) ([]OwnedResource, error) {
	if e.inventory != nil {
		return e.inventory(ctx, instance)
	}
	return e.Engine.Inventory(ctx, instance)
}
func deletedJob(t *testing.T, s *Service) Job {
	t.Helper()
	j := mustJob(t, s, "workspace")
	mustContainer(t, s, j, "worker", PortInput{80, 4101})
	if e := s.DeleteJob(context.Background(), j.PublicID); e != nil {
		t.Fatal(e)
	}
	j, e := s.Store.job(context.Background(), j.PublicID)
	if e != nil {
		t.Fatal(e)
	}
	return j
}
func assertDeletionHistory(t *testing.T, s *Store, want Job) {
	t.Helper()
	got, e := s.job(context.Background(), want.PublicID)
	if e != nil {
		t.Fatal(e)
	}
	if got.Status != "deleted" || got.DeletedAt == nil || want.DeletedAt == nil || *got.DeletedAt != *want.DeletedAt {
		t.Fatalf("history changed: status=%q deleted_at=%v, want %v", got.Status, got.DeletedAt, want.DeletedAt)
	}
}
func expiredJob(t *testing.T, s *Service) Job {
	t.Helper()
	j := deletedJob(t, s)
	old := time.Now().UTC().AddDate(0, 0, -31).Format(time.RFC3339Nano)
	if _, e := s.Store.DB.Exec("UPDATE jobs SET deleted_at=? WHERE id=?", old, j.ID); e != nil {
		t.Fatal(e)
	}
	j.DeletedAt = &old
	return j
}
func TestRepeatedDeleteKeepsOriginalRetentionDate(t *testing.T) {
	s, _ := setup(t)
	j := expiredJob(t, s)
	if e := s.DeleteJob(context.Background(), j.PublicID); e != nil {
		t.Fatal(e)
	}
	assertDeletionHistory(t, s.Store, j)
	if e := s.Retain(context.Background(), 30); e != nil {
		t.Fatal(e)
	}
	_, e := s.Store.job(context.Background(), j.PublicID)
	faultStatus(t, e, 404)
}
func TestRepeatedDeleteFailureKeepsHistory(t *testing.T) {
	for _, stage := range []string{"inspect", "inventory", "cancel"} {
		t.Run(stage, func(t *testing.T) {
			s, f := setup(t)
			j := deletedJob(t, s)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			injected := fmt.Errorf("Docker unavailable")
			override := readOverrideEngine{Engine: f}
			if stage == "inspect" {
				override.inspect = func(context.Context, string, string) (Observed, error) { return Observed{}, injected }
			} else {
				override.inventory = func(context.Context, string) ([]OwnedResource, error) {
					if stage == "cancel" {
						cancel()
						return nil, ctx.Err()
					}
					return nil, injected
				}
			}
			s.Engine = override
			e := s.DeleteJob(ctx, j.PublicID)
			if stage == "cancel" {
				if !errors.Is(e, context.Canceled) {
					t.Fatalf("want cancellation, got %v", e)
				}
			} else if !errors.Is(e, injected) {
				t.Fatalf("want Docker failure, got %v", e)
			}
			assertDeletionHistory(t, s.Store, j)
			s.Engine = f
			if e = s.DeleteJob(context.Background(), j.PublicID); e != nil {
				t.Fatal(e)
			}
			assertDeletionHistory(t, s.Store, j)
		})
	}
}
func TestRepeatedDeleteCrashKeepsHistory(t *testing.T) {
	if os.Getenv("RUNNER_DELETE_CRASH_HELPER") == "1" {
		store, e := OpenStore(os.Getenv("RUNNER_DELETE_CRASH_DB"))
		if e != nil {
			os.Exit(2)
		}
		f := newFake()
		engine := readOverrideEngine{Engine: f, inspect: func(context.Context, string, string) (Observed, error) { os.Exit(73); return Observed{}, nil }}
		_ = NewService(store, engine).DeleteJob(context.Background(), os.Getenv("RUNNER_DELETE_CRASH_JOB"))
		os.Exit(3)
	}
	s, _ := setup(t)
	j := deletedJob(t, s)
	var filename string
	if e := s.Store.DB.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&filename); e != nil {
		t.Fatal(e)
	}
	if e := s.Store.DB.Close(); e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRepeatedDeleteCrashKeepsHistory$")
	cmd.Env = append(os.Environ(), "RUNNER_DELETE_CRASH_HELPER=1", "RUNNER_DELETE_CRASH_DB="+filename, "RUNNER_DELETE_CRASH_JOB="+j.PublicID)
	if e := cmd.Run(); e == nil {
		t.Fatal("helper did not crash")
	} else {
		exit, ok := e.(*exec.ExitError)
		if !ok || exit.ExitCode() != 73 {
			t.Fatalf("unexpected helper exit: %v", e)
		}
	}
	reopened, e := OpenStore(filename)
	if e != nil {
		t.Fatal(e)
	}
	defer reopened.DB.Close()
	assertDeletionHistory(t, reopened, j)
}
func TestRepeatedDeleteStillChecksOwnership(t *testing.T) {
	s, f := setup(t)
	j := deletedJob(t, s)
	c := j.Containers[0]
	f.resources["container/"+c.PhysicalName] = Observed{ID: "foreign-id", Labels: map[string]string{"foreign": "true"}}
	before := f.mutations
	if e := s.DeleteJob(context.Background(), j.PublicID); !errors.Is(e, ErrOwnership) {
		t.Fatalf("want ownership mismatch, got %v", e)
	}
	if f.mutations != before {
		t.Fatal("foreign resource mutated")
	}
	assertDeletionHistory(t, s.Store, j)
}
func TestRetentionConfirmsRegisteredResourcesAbsent(t *testing.T) {
	for _, kind := range []string{"network", "volume", "container"} {
		t.Run(kind, func(t *testing.T) {
			s, f := setup(t)
			j := expiredJob(t, s)
			r := j.Network
			if kind == "volume" {
				r = j.Volumes[0].Resource
			} else if kind == "container" {
				r = j.Containers[0].Resource
			}
			// Reintroduce a registered physical name after the last reconciliation.
			f.create(kind, r.PhysicalName, s.labels(j, r))
			before := f.mutations
			if e := s.Retain(context.Background(), 30); e != nil {
				t.Fatal(e)
			}
			assertDeletionHistory(t, s.Store, j)
			if before != f.mutations {
				t.Fatal("retention mutated Docker")
			}
			delete(f.resources, kind+"/"+r.PhysicalName)
			if e := s.Retain(context.Background(), 30); e != nil {
				t.Fatal(e)
			}
			_, e := s.Store.job(context.Background(), j.PublicID)
			faultStatus(t, e, 404)
		})
	}
}
func TestRetentionConfirmsUnregisteredResourcesAbsent(t *testing.T) {
	for _, kind := range []string{"network", "volume", "container"} {
		t.Run(kind, func(t *testing.T) {
			s, f := setup(t)
			j := expiredJob(t, s)
			r := Resource{Kind: kind, Name: "orphan", PhysicalName: physical()}
			f.create(kind, r.PhysicalName, s.labels(j, r))
			before := f.mutations
			if e := s.Retain(context.Background(), 30); e != nil {
				t.Fatal(e)
			}
			assertDeletionHistory(t, s.Store, j)
			if before != f.mutations {
				t.Fatal("retention mutated Docker")
			}
			// Even a saved finding must not block purge after fresh checks establish
			// the cause was removed; delete its stale metadata atomically with the Job.
			if e := s.reconcileInventory(context.Background()); e != nil {
				t.Fatal(e)
			}
			delete(f.resources, kind+"/"+r.PhysicalName)
			if e := s.Retain(context.Background(), 30); e != nil {
				t.Fatal(e)
			}
			_, e := s.Store.job(context.Background(), j.PublicID)
			faultStatus(t, e, 404)
			findings, e := s.Store.findings(context.Background(), j.PublicID)
			if e != nil || len(findings) != 0 {
				t.Fatal("stale finding retained", findings, e)
			}
		})
	}
}
func TestRetentionDefersOnUncertainDockerState(t *testing.T) {
	for _, stage := range []string{"inspect", "inventory", "ownership", "cancel"} {
		t.Run(stage, func(t *testing.T) {
			s, f := setup(t)
			j := expiredJob(t, s)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			failure := fmt.Errorf("Docker unavailable")
			override := readOverrideEngine{Engine: f}
			switch stage {
			case "inspect":
				override.inspect = func(context.Context, string, string) (Observed, error) { return Observed{}, failure }
			case "inventory":
				override.inventory = func(context.Context, string) ([]OwnedResource, error) { return nil, failure }
			case "ownership":
				f.resources["network/"+j.Network.PhysicalName] = Observed{ID: "foreign-id", Labels: map[string]string{}}
			case "cancel":
				override.inventory = func(context.Context, string) ([]OwnedResource, error) { cancel(); return nil, ctx.Err() }
			}
			s.Engine = override
			before := f.mutations
			if e := s.Retain(ctx, 30); e == nil {
				t.Fatal("expected deferred purge error")
			}
			assertDeletionHistory(t, s.Store, j)
			if f.mutations != before {
				t.Fatal("retention mutated Docker")
			}
			delete(f.resources, "network/"+j.Network.PhysicalName)
			s.Engine = f
			if e := s.Retain(context.Background(), 30); e != nil {
				t.Fatal(e)
			}
			_, e := s.Store.job(context.Background(), j.PublicID)
			faultStatus(t, e, 404)
		})
	}
}
func TestRetentionIgnoresOtherOwnersAndOtherJobs(t *testing.T) {
	s, f := setup(t)
	j := expiredJob(t, s)
	other := mustJob(t, s)
	for _, labels := range []map[string]string{{labelPrefix + "instance": "another-instance", labelPrefix + "job": j.PublicID}, {labelPrefix + "instance": s.Store.Instance, labelPrefix + "job": other.PublicID}} {
		f.create("volume", physical(), labels)
	}
	before := f.mutations
	if e := s.Retain(context.Background(), 30); e != nil {
		t.Fatal(e)
	}
	_, e := s.Store.job(context.Background(), j.PublicID)
	faultStatus(t, e, 404)
	if before != f.mutations {
		t.Fatal("foreign resource mutated")
	}
}
func TestRetentionChecksOutsideTransactionUnderJobLock(t *testing.T) {
	s, f := setup(t)
	j := expiredJob(t, s)
	checked := 0
	check := func(ctx context.Context) {
		t.Helper()
		checked++
		// A read must be able to acquire the sole SQLite connection while Docker
		// is being inspected. Holding a transaction across it would time out.
		probe, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if e := s.Store.DB.PingContext(probe); e != nil {
			t.Fatal("Docker call inside SQLite transaction", e)
		}
		s.locks.mu.Lock()
		entry := s.locks.entries[j.PublicID]
		s.locks.mu.Unlock()
		if entry == nil {
			t.Fatal("Job not locked")
		}
		if entry.mu.TryLock() {
			entry.mu.Unlock()
			t.Fatal("Job not locked")
		}
	}
	s.Engine = readOverrideEngine{Engine: f, inspect: func(ctx context.Context, k, n string) (Observed, error) { check(ctx); return f.Inspect(ctx, k, n) }, inventory: func(ctx context.Context, i string) ([]OwnedResource, error) { check(ctx); return f.Inventory(ctx, i) }}
	if e := s.Retain(context.Background(), 30); e != nil {
		t.Fatal(e)
	}
	if checked != 4 {
		t.Fatalf("want 3 resource inspections plus inventory, got %d", checked)
	}
}
func TestPurgeRechecksDeletionPredicate(t *testing.T) {
	for _, change := range []string{"status", "timestamp"} {
		t.Run(change, func(t *testing.T) {
			s, _ := setup(t)
			j := expiredJob(t, s)
			if change == "status" {
				if _, e := s.Store.DB.Exec("UPDATE jobs SET status='deleting' WHERE id=?", j.ID); e != nil {
					t.Fatal(e)
				}
			} else {
				if _, e := s.Store.DB.Exec("UPDATE jobs SET deleted_at=? WHERE id=?", now(), j.ID); e != nil {
					t.Fatal(e)
				}
			}
			if e := s.Store.purgeJob(context.Background(), j, now()); e != nil {
				t.Fatal(e)
			}
			if _, e := s.Store.job(context.Background(), j.PublicID); e != nil {
				t.Fatal("changed Job purged", e)
			}
		})
	}
}

func TestRetentionChecksRecordedDockerIdentity(t *testing.T) {
	s, f := setup(t)
	j := expiredJob(t, s)
	id := "confirmed-container-id"
	if _, e := s.Store.DB.Exec("UPDATE containers SET docker_id=? WHERE job_id=?", id, j.ID); e != nil {
		t.Fatal(e)
	}
	// The resource has been renamed and no longer appears in labelled inventory,
	// but its recorded immutable identity must still prevent history deletion.
	s.Engine = readOverrideEngine{Engine: f, inspect: func(ctx context.Context, kind, reference string) (Observed, error) {
		if kind == "container" && reference == id {
			return Observed{ID: id, Labels: map[string]string{}}, nil
		}
		return f.Inspect(ctx, kind, reference)
	}}
	if e := s.Retain(context.Background(), 30); !errors.Is(e, ErrOwnership) {
		t.Fatalf("recorded resource identity not checked: %v", e)
	}
	assertDeletionHistory(t, s.Store, j)
	s.Engine = f
	if e := s.Retain(context.Background(), 30); e != nil {
		t.Fatal(e)
	}
	_, e := s.Store.job(context.Background(), j.PublicID)
	faultStatus(t, e, 404)
}
