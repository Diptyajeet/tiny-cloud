package image

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Diptyajeet/tiny-cloud/internal/testutil"
)

// Whiteouts are only right if the kernel's overlayfs agrees with them.
func TestWhiteoutsOnRealOverlay(t *testing.T) {
	testutil.Privileged(t)
	d := testutil.DataDir(t)
	for _, n := range []string{"low", "top", "up", "work", "m"} {
		if err := os.Mkdir(filepath.Join(d, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	o := UnpackOptions{Shift: 100000, Whiteouts: true}
	low := archive(t, reg("gone", "x"), reg("stays", "x"), dir("d"), reg("d/old", "x"), dir("w"), reg("w/old", "x"))
	top := archive(t, reg(".wh.gone", ""), dir("d"), reg("d/new", "x"), reg("d/.wh..wh..opq", ""), reg("w/.wh.old", ""))
	for n, a := range map[string][]byte{"low": low, "top": top} {
		if err := Unpack(bytes.NewReader(a), filepath.Join(d, n), o); err != nil {
			t.Fatal(err)
		}
	}
	m := filepath.Join(d, "m")
	opts := "lowerdir=" + d + "/top:" + d + "/low,upperdir=" + d + "/up,workdir=" + d + "/work"
	if err := unix.Mount("overlay", m, "overlay", 0, opts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(m, 0); err != nil {
			t.Error(err)
		}
	})
	for f, want := range map[string]bool{"gone": false, "stays": true, "d/old": false, "d/new": true, "w/old": false, "w": true} {
		if got := exists(filepath.Join(m, f)); got != want {
			t.Errorf("%s exists=%v, want %v", f, got, want)
		}
	}
	var st unix.Stat_t
	if err := unix.Lstat(filepath.Join(m, "stays"), &st); err != nil || st.Uid != 100000 {
		t.Errorf("owner %d, %v", st.Uid, err)
	}
	if err := Unpack(bytes.NewReader(archive(t, reg(".wh...", ""))), filepath.Join(d, "low"), o); err == nil {
		t.Error("whiteout of .. accepted")
	}
}
