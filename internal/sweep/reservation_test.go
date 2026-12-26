package sweep

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestReserveRunDirRejectsExistingRun(t *testing.T) {
	out := filepath.Join(t.TempDir(), "results")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	first, err := reserveRunDir(out, now)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(out, "20260102-030405")
	if first != want {
		t.Fatalf("run path = %q, want %q", first, want)
	}
	files := map[string]string{
		"manifest.json":              "original manifest",
		"results.jsonl":              "original results",
		"report.md":                  "original report",
		filepath.Join("logs", "run"): "original log",
	}
	for name, body := range files {
		write(t, first, name, body)
	}
	// Both calls must use the same second-resolution timestamp.
	if second, err := reserveRunDir(out, now.Add(500*time.Millisecond)); !errors.Is(err, os.ErrExist) || second != "" {
		t.Fatalf("second reservation = %q, %v; want an existing-directory error", second, err)
	}
	for name, body := range files {
		got, err := os.ReadFile(filepath.Join(first, name))
		if err != nil || string(got) != body {
			t.Errorf("%s changed: %q, %v", name, got, err)
		}
	}
	next, err := reserveRunDir(out, now.Add(time.Second))
	if err != nil || next != filepath.Join(out, "20260102-030406") {
		t.Fatalf("next reservation = %q, %v", next, err)
	}
	if info, err := os.Stat(filepath.Join(next, "logs")); err != nil || !info.IsDir() {
		t.Fatalf("next logs directory missing: %v", err)
	}
}

func TestReserveRunDirConcurrentSameTimestamp(t *testing.T) {
	out := filepath.Join(t.TempDir(), "results")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	type reservation struct {
		dir string
		err error
	}
	start := make(chan struct{})
	done := make(chan reservation, 2)
	for range 2 {
		go func() {
			<-start
			dir, err := reserveRunDir(out, now)
			done <- reservation{dir, err}
		}()
	}
	close(start)
	var successes, collisions int
	for range 2 {
		r := <-done
		switch {
		case r.err == nil && r.dir == filepath.Join(out, "20260102-030405"):
			successes++
		case errors.Is(r.err, os.ErrExist) && r.dir == "":
			collisions++
		default:
			t.Errorf("unexpected reservation: %+v", r)
		}
	}
	if successes != 1 || collisions != 1 {
		t.Fatalf("successes = %d, collisions = %d; want one of each", successes, collisions)
	}
}

func TestReserveRunDirRejectsExistingNonDirectory(t *testing.T) {
	out := t.TempDir()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	path := write(t, out, "20260102-030405", "original file")
	if dir, err := reserveRunDir(out, now); !errors.Is(err, os.ErrExist) || dir != "" {
		t.Fatalf("reservation = %q, %v; want an existing-path error", dir, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "original file" {
		t.Fatalf("existing file changed: %q, %v", got, err)
	}
}

func TestReserveRunDirRejectsExistingDirectorySymlink(t *testing.T) {
	out := t.TempDir()
	target := t.TempDir()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sentinel := write(t, target, "results.jsonl", "original target evidence")
	leaf := filepath.Join(out, "20260102-030405")
	if err := os.Symlink(target, leaf); err != nil {
		// Directory symlinks may require additional privilege on Windows,
		// or may not be supported by the host filesystem.
		if errors.Is(err, os.ErrPermission) || errors.Is(err, errors.ErrUnsupported) ||
			errors.Is(err, syscall.ENOTSUP) || (runtime.GOOS == "windows" &&
			(errors.Is(err, syscall.Errno(1314)) || errors.Is(err, syscall.Errno(50)))) {
			t.Skipf("directory symlink unavailable: %v", err)
		}
		t.Fatal(err)
	}
	if dir, err := reserveRunDir(out, now); !errors.Is(err, os.ErrExist) || dir != "" {
		t.Errorf("reservation = %q, %v; want an existing-path error", dir, err)
	}
	info, err := os.Lstat(leaf)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("original symlink changed: %v", err)
	}
	got, err := os.ReadFile(sentinel)
	if err != nil || string(got) != "original target evidence" {
		t.Errorf("target sentinel changed: %q, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(target, "logs")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unexpected logs path in symlink target: %v", err)
	}
}

func TestReserveRunDirRejectsFileParent(t *testing.T) {
	root := t.TempDir()
	out := write(t, root, "results", "original parent file")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if dir, err := reserveRunDir(out, now); err == nil || dir != "" {
		t.Fatalf("reservation = %q, %v; want an invalid-parent error", dir, err)
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != "original parent file" {
		t.Errorf("parent file changed: %q, %v", got, err)
	}
}
