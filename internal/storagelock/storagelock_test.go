package storagelock

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAcquireCreatesTheFolderAndTheLockFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "storage", "nested")
	lock, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := os.Stat(filepath.Join(dir, FileName)); err != nil {
		t.Fatal(err)
	}
}

func TestSecondAcquireFailsUntilTheFirstCloses(t *testing.T) {
	dir := t.TempDir()
	first, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	// flock locks belong to the open file, so a second open in this process
	// conflicts the same way another process would.
	second, err := Acquire(dir)
	if second != nil || !errors.Is(err, ErrInUse) {
		t.Fatalf("second lock %v, error %v", second, err)
	}
	want := "Another Skypixel bot is already using the storage folder " + dir + ". Stop it before you start this one."
	if err.Error() != want || strings.Contains(err.Error(), "\n") {
		t.Fatalf("error %q", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	third, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
}

// The Python bot takes the same flock, so a Python process cannot lock the
// folder while the Go bot holds it.
func TestPythonSeesTheGoLock(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3 on PATH")
	}
	dir := t.TempDir()
	lock, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	script := `
import fcntl, sys
with open(sys.argv[1], "a") as file:
    try:
        fcntl.flock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        print("locked")
    else:
        print("free")
`
	output, err := exec.Command(python, "-I", "-c", script, filepath.Join(dir, FileName)).CombinedOutput()
	if err != nil || strings.TrimSpace(string(output)) != "locked" {
		t.Fatalf("python: %v\n%s", err, output)
	}
}
