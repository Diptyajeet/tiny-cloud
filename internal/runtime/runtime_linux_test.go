package runtime

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/testutil"
)

var testCtx = context.Background()

type fixture struct {
	*Runtime
	t     *testing.T
	dir   string
	self  string
	layer string
	group string
	n     int
}

// setup is for tests that only look at their own containers.
func setup(t *testing.T) *fixture {
	testutil.Privileged(t)
	t.Parallel()
	return setupSerial(t)
}

var groups atomic.Int32

func setupSerial(t *testing.T) *fixture {
	testutil.Privileged(t)
	dir := testutil.DataDir(t)
	f := &fixture{t: t, dir: dir, layer: filepath.Join(dir, "layer"), group: fmt.Sprintf("tctest-%d-%d", os.Getpid(), groups.Add(1))}
	f.self = testutil.Build(t, "github.com/Diptyajeet/tiny-cloud/cmd/tcloud", filepath.Join(dir, "tcloud"))
	if err := os.MkdirAll(f.layer, 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.Build(t, "./testdata/probe", filepath.Join(f.layer, "probe"))
	for _, p := range []string{"", "probe"} {
		if err := os.Chown(filepath.Join(f.layer, p), IDBase, IDBase); err != nil {
			t.Fatal(err)
		}
	}
	r, err := New(filepath.Join(dir, "containers"), f.group, f.self)
	if err != nil {
		t.Fatal(err)
	}
	f.Runtime = r
	t.Cleanup(func() {
		cs, err := r.List()
		if err != nil {
			t.Error(err)
		}
		for _, c := range cs {
			if err := r.Delete(testCtx, c.ID); err != nil {
				t.Errorf("delete %s: %v", c.ID, err)
			}
		}
		if err := r.Close(); err != nil {
			t.Errorf("parent cgroup: %v", err)
		}
	})
	return f
}

func (f *fixture) spec(args ...string) Spec {
	f.n++
	return Spec{ID: fmt.Sprintf("c%d", f.n), Hostname: "box", Layers: []string{f.layer},
		Args: append([]string{"/probe"}, args...), Env: []string{"A=1"}, Memory: 64 << 20, CPU: 1, Pids: 64}
}

func (f *fixture) start(s Spec, secrets ...string) string {
	f.t.Helper()
	if err := f.Create(s); err != nil {
		f.t.Fatal(err)
	}
	if err := f.Start(testCtx, s.ID, secrets); err != nil {
		f.t.Fatal(err)
	}
	return s.ID
}

func (f *fixture) wait(id string) (Info, string) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(testCtx, 30*time.Second)
	defer cancel()
	info, err := f.Wait(ctx, id)
	if err != nil {
		f.t.Fatalf("wait: %v; output so far:\n%s", err, f.logs(id))
	}
	return info, f.logs(id)
}

func (f *fixture) logs(id string) string {
	var b bytes.Buffer
	if err := TailLogs(testCtx, f.LogPath(id), -1, false, nil, &b); err != nil {
		f.t.Fatal(err)
	}
	return b.String()
}

func (f *fixture) run(args ...string) (Info, string) {
	f.t.Helper()
	return f.wait(f.start(f.spec(args...)))
}

func TestIsolation(t *testing.T) {
	f := setup(t)
	_, out := f.run("inspect")
	for _, want := range []string{
		"hostname box\n", "uid 0 gid 0\n", "cwd /\n", "visible processes 2\n",
		"root dev,etc,probe,proc\n", "0::/\n", "NoNewPrivs:\t1\n", "Seccomp:\t2\n",
		"CapBnd:\t00000000000005fb\n", "CapEff:\t00000000000005fb\n", "CapInh:\t0000000000000000\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(out, f.dir+"/tcloud") {
		t.Error("the host's filesystem is visible in mountinfo")
	}
	if t.Failed() {
		t.Log(out)
	}
	if h, _ := os.Hostname(); h == "box" {
		t.Error("the container changed the host's hostname")
	}
}

func TestAttacksAreDenied(t *testing.T) {
	f := setup(t)
	s := f.spec("attack")
	s.Env = append(s.Env, "TMPDIR=/")
	_, out := f.wait(f.start(s))
	if strings.Contains(out, "ALLOWED") || strings.Count(out, " denied: ") != 19 {
		t.Errorf("unexpected result:\n%s", out)
	}
}

func TestFilesystem(t *testing.T) {
	f := setup(t)
	host := filepath.Join(f.dir, "volume")
	if err := os.Mkdir(host, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(host, IDBase, IDBase); err != nil {
		t.Fatal(err)
	}
	s := f.spec("write", "/data/x", "kept")
	s.Mounts = []Mount{{Source: host, Target: "/data"}}
	if i, out := f.wait(f.start(s)); i.ExitCode != 0 {
		t.Fatal(out)
	}
	if b, _ := os.ReadFile(filepath.Join(host, "x")); string(b) != "kept" {
		t.Errorf("volume content %q", b)
	}
	s = f.spec("write", "/data/x", "no")
	s.Mounts = []Mount{{Source: host, Target: "/data", ReadOnly: true}}
	if i, out := f.wait(f.start(s)); i.ExitCode == 0 || !strings.Contains(out, "read-only") {
		t.Errorf("wrote to a read-only mount: %s", out)
	}
	if i, _ := f.run("write", "/private", "x"); i.ExitCode != 0 {
		t.Error("cannot write to own root")
	}
	if i, _ := f.run("read", "/private"); i.ExitCode == 0 {
		t.Error("one container sees another's writes")
	}
	if _, err := os.Stat(filepath.Join(f.layer, "private")); err == nil {
		t.Error("a container changed a shared layer")
	}
}

// A malicious image can make the mount point a symlink to a host path.
func TestMountTargetSymlinkCannotEscape(t *testing.T) {
	f := setup(t)
	victim := filepath.Join(f.dir, "victim")
	if err := os.Mkdir(victim, 0o777); err != nil {
		t.Fatal(err)
	}
	evil := filepath.Join(f.dir, "evil")
	if err := os.Mkdir(evil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(evil, "data")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(evil, "etc")); err != nil {
		t.Fatal(err)
	}
	_ = os.Chown(evil, IDBase, IDBase)
	s := f.spec("exit", "0")
	s.Layers = []string{evil, f.layer}
	s.Mounts = []Mount{{Source: f.layer, Target: "/data/deep/dir", ReadOnly: true}}
	if err := f.Create(s); err != nil {
		t.Fatal(err)
	}
	err := f.Start(testCtx, s.ID, nil)
	if err == nil {
		f.wait(s.ID)
	}
	ents, _ := os.ReadDir(victim)
	if len(ents) != 0 {
		t.Errorf("host directory was modified: %v", ents)
	}
}

func TestSecretsStayOffDisk(t *testing.T) {
	f := setup(t)
	const secret = "s3cr3t-value-9f"
	id := f.start(f.spec("env"), "TOKEN="+secret)
	_, out := f.wait(id)
	if !strings.Contains(out, "TOKEN="+redacted) {
		t.Errorf("secret did not reach the application: %s", out)
	}
	hold := f.start(f.spec("graceful"), "TOKEN="+secret)
	if b, err := exec.Command("grep", "-rl", secret, filepath.Join(f.dir, "containers")).Output(); len(b) > 0 {
		t.Errorf("secret found on disk in %s (%v)", b, err)
	}
	cmdlines, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, c := range cmdlines {
		if b, _ := os.ReadFile(c); bytes.Contains(b, []byte(secret)) {
			t.Errorf("secret visible in %s", c)
		}
	}
	_ = f.Kill(testCtx, hold)
}

func TestLifecycle(t *testing.T) {
	f := setup(t)
	if i, _ := f.run("exit", "42"); i.ExitCode != 42 {
		t.Errorf("exit code %d, want 42", i.ExitCode)
	}
	if i, out := f.run("orphan"); i.ExitCode != 0 {
		t.Errorf("init does not reap: %s", out)
	}
	id := f.start(f.spec("graceful"))
	testutil.Eventually(t, 10*time.Second, "app to be ready", func() bool { return strings.Contains(f.logs(id), "ready") })
	if err := f.Stop(testCtx, id, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if i, out := f.wait(id); i.ExitCode != 7 || !strings.Contains(out, "bye") {
		t.Errorf("SIGTERM not forwarded: code %d, output %s", i.ExitCode, out)
	}
	id = f.start(f.spec("stubborn"))
	testutil.Eventually(t, 10*time.Second, "app to be ready", func() bool { return strings.Contains(f.logs(id), "ready") })
	if err := f.Stop(testCtx, id, 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if i, _ := f.wait(id); i.ExitCode != 137 || i.OOMKilled {
		t.Errorf("stubborn app: %+v", i)
	}
	s := f.spec("x")
	s.Args = []string{"/missing"}
	if err := f.Create(s); err != nil {
		t.Fatal(err)
	}
	if err := f.Start(testCtx, s.ID, nil); err == nil || !strings.Contains(err.Error(), "/missing") {
		t.Errorf("missing command: %v", err)
	}
}

func TestMemoryLimit(t *testing.T) {
	f := setup(t)
	i, out := f.run("memhog")
	if !i.OOMKilled || i.ExitCode != 137 {
		t.Errorf("memory hog: %+v\n%s", i, out)
	}
}

func TestForkBombIsContained(t *testing.T) {
	f := setup(t)
	s := f.spec("forkbomb")
	s.Pids, s.Memory = 40, 256<<20
	id := f.start(s)
	testutil.Eventually(t, 30*time.Second, "forks to be refused", func() bool {
		if n := f.Stats(id).Pids; n > 40 {
			t.Fatalf("%d processes, limit 40", n)
		}
		return f.parent.child(id).keyed("pids.events", "max") > 0
	})
	if err := f.Kill(testCtx, id); err != nil {
		t.Fatal(err)
	}
}

func TestCPULimit(t *testing.T) {
	f := setup(t)
	s := f.spec("spin")
	s.CPU = 0.2
	id := f.start(s)
	begin, c0 := time.Now(), f.Stats(id).CPUTime
	testutil.Eventually(t, 20*time.Second, "throttled cpu time", func() bool { return f.Stats(id).CPUTime-c0 > 400*time.Millisecond })
	// 0.4s of CPU at 0.2 cores takes 2s; allow one period of slack either way.
	if el := time.Since(begin); el < 1700*time.Millisecond {
		t.Errorf("used 0.4s of CPU in %v, so the limit is not enforced", el)
	}
}

// A second Runtime stands for the agent after a restart.
func TestRecoveryAfterAgentRestart(t *testing.T) {
	f := setup(t)
	id := f.start(f.spec("graceful"))
	r2, err := New(filepath.Join(f.dir, "containers"), f.group, f.self)
	if err != nil {
		t.Fatal(err)
	}
	i, err := r2.Inspect(id)
	if err != nil || i.Status != Running {
		t.Fatalf("not recovered: %+v %v", i, err)
	}
	testutil.Eventually(t, 10*time.Second, "app to be ready", func() bool { return strings.Contains(f.logs(id), "ready") })
	if err := r2.Stop(testCtx, id, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if i, _ := r2.Inspect(id); i.ExitCode != 7 {
		t.Errorf("exit code lost across restart: %+v", i)
	}
}

func TestKilledShimTakesContainerDown(t *testing.T) {
	f := setup(t)
	id := f.start(f.spec("stubborn"))
	var st stateFile
	if err := readJSON(f.path(id, fileState), &st); err != nil {
		t.Fatal(err)
	}
	p, _ := os.FindProcess(st.ShimPid)
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, 10*time.Second, "exited state", func() bool {
		i, err := f.Inspect(id)
		return err == nil && i.Status == Exited
	})
	if err := f.Delete(testCtx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/proc/" + fmt.Sprint(st.InitPid)); err == nil {
		if s, err := startTime(st.InitPid); err == nil && s == st.InitStart {
			t.Error("container survived its shim")
		}
	}
}

// hostState lists everything a leaked container would show up in.
func hostState(t *testing.T, f *fixture) string {
	t.Helper()
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	groups, _ := filepath.Glob(filepath.Join(string(f.parent), "*", "cgroup.procs"))
	links, _ := os.ReadDir("/sys/class/net")
	dirs, _ := os.ReadDir(filepath.Join(f.dir, "containers"))
	procs := 0
	cmdlines, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, c := range cmdlines {
		b, _ := os.ReadFile(c)
		if s := string(b); strings.HasPrefix(s, "/probe") || strings.HasPrefix(s, f.self) || strings.Contains(s, InitCommand) {
			procs++
		}
	}
	return fmt.Sprintf("mounts=%d cgroups=%d links=%d dirs=%d procs=%d",
		bytes.Count(mounts, []byte("\n")), len(groups), len(links), len(dirs), procs)
}

// Ending a container must not flush the disk for everybody else.
func TestOverlayIsVolatile(t *testing.T) {
	f := setup(t)
	id := f.start(f.spec("stubborn"))
	i, err := f.Inspect(id)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/mountinfo", i.Pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, " / / ") && strings.Contains(l, " - overlay ") {
			if !strings.Contains(l, "volatile") {
				t.Errorf("mounted without volatile: %s", l)
			}
			return
		}
	}
	t.Errorf("no overlay root found in:\n%s", b)
}

func Test100CyclesLeakNothing(t *testing.T) {
	f := setupSerial(t)
	before := hostState(t, f)
	for i := range 100 {
		id := f.start(f.spec("stubborn"))
		if err := f.Stop(testCtx, id, 0); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
		if err := f.Delete(testCtx, id); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
	}
	// Shim processes finish an instant after their exit file appears.
	var after string
	defer func() {
		if t.Failed() {
			t.Logf("before: %s\nafter:  %s", before, after)
		}
	}()
	testutil.Eventually(t, 10*time.Second, "shims to finish", func() bool { after = hostState(t, f); return after == before })
	t.Logf("before and after: %s", after)
}
