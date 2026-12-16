package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLockSubprocess(t *testing.T) {
	if os.Getenv("RUNNER_LOCK_HELPER") == "1" {
		f, e := AcquireLock(os.Getenv("RUNNER_TEST_LOCK"))
		if e != nil {
			os.Exit(42)
		}
		f.Close()
		os.Exit(0)
	}
	path := filepath.Join(t.TempDir(), "runner.lock")
	lock, e := AcquireLock(path)
	if e != nil {
		t.Fatal(e)
	}
	child := func(port, db string) error {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLockSubprocess$")
		cmd.Env = append(os.Environ(), "RUNNER_LOCK_HELPER=1", "RUNNER_TEST_LOCK="+path, "HTTP_PORT="+port, "DATABASE_PATH="+db)
		return cmd.Run()
	}
	e = child("9099", "/tmp/another-runner.db")
	if exit, ok := e.(*exec.ExitError); !ok || exit.ExitCode() != 42 {
		t.Fatalf("second process acquired lock: %v", e)
	}
	if e = lock.Close(); e != nil {
		t.Fatal(e)
	}
	if e = child("8081", "/tmp/third-runner.db"); e != nil {
		t.Fatalf("lock not released on close: %v", e)
	}
	if _, e = os.Stat(path); e != nil {
		t.Fatal("lock inode removed")
	}
}
