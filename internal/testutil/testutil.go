// Package testutil holds helpers shared by the integration tests.
package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// Privileged skips a test that needs root on Linux. CI sets
// TCLOUD_PRIVILEGED=1, which turns a missing privilege into a failure, so
// these tests can never be skipped there unnoticed.
func Privileged(t testing.TB) {
	t.Helper()
	if os.Getenv("TCLOUD_PRIVILEGED") != "1" {
		t.Skip("set TCLOUD_PRIVILEGED=1 inside a disposable machine to run this test")
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Fatal("TCLOUD_PRIVILEGED=1 needs root on Linux")
	}
}

// Build compiles a package from this module as a static binary.
func Build(t testing.TB, pkg, out string) string {
	t.Helper()
	cmd := exec.Command("go", "build", "-o", out, pkg)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, b)
	}
	return out
}

// DataDir returns a directory on a filesystem that overlayfs accepts, and that
// container root (an unprivileged host user) can walk into.
func DataDir(t testing.TB) string {
	t.Helper()
	base := os.Getenv("TCLOUD_TEST_DATA")
	if base == "" {
		base = os.TempDir()
	}
	d, err := os.MkdirTemp(base, "tcloud-test-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d, 0o711); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(d); err != nil {
			t.Errorf("remove test data: %v", err)
		}
	})
	return d
}

// Eventually polls until ok returns true, and fails the test at the deadline.
func Eventually(t testing.TB, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(d); ; {
		if ok() {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("timed out after %v waiting for %s", d, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ModuleRoot returns the repository's root directory.
func ModuleRoot(t testing.TB) string {
	t.Helper()
	d, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
		if filepath.Dir(d) == d {
			t.Fatal("go.mod not found")
		}
		d = filepath.Dir(d)
	}
}
