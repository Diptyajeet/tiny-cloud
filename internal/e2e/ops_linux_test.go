package e2e

import (
	"bytes"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// secretValue is long and unusual, so that finding it anywhere is no accident.
const secretValue = "s3cr3t-Zebra-9f8e7d6c5b4a"

// search returns every file below dir that contains the secret.
func search(t *testing.T, dir string) (found []string) {
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil // containers come and go
		}
		if b, err := os.ReadFile(p); err == nil && bytes.Contains(b, []byte(secretValue)) {
			found = append(found, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestSecretsAndBackup(t *testing.T) {
	c := newCluster(t, 1)
	d := c.project("web", "replicas: 2\n")
	// Before the first deploy, and again changed while running.
	set := func(v string) {
		t.Helper()
		if out, err := c.run(d, v, c.bin, "secrets", "set", "API_KEY"); err != nil || strings.Contains(out, v) {
			t.Fatalf("set secret: %v\n%s", err, out)
		}
	}
	set("first-value")
	c.mustRelease(d, "v1")
	if b := c.get("web", "/env?name=API_KEY"); b != "first-value" {
		t.Fatalf("secret in the app: %q", b)
	}
	l := c.startLoad("web", 8)
	set(secretValue)
	l.stop(t, "secret change")
	if b := c.get("web", "/env?name=API_KEY"); b != secretValue {
		t.Fatalf("changed secret in the app: %q", b)
	}

	// The value must not show up anywhere else.
	if f := search(t, c.dir); len(f) > 0 {
		t.Errorf("secret found in files: %v", f)
	}
	if ps := sh("ps", "-eo", "args"); strings.Contains(ps, secretValue) {
		t.Error("secret found in process arguments")
	}
	for _, p := range []string{"/v1/apps", "/v1/apps/web", "/v1/apps/web/secrets", "/v1/apps/web/logs", "/v1/apps/web/releases", "/v1/nodes", "/metrics"} {
		code, b := c.apiGet(p, c.token())
		if code != 200 || strings.Contains(b, secretValue) {
			t.Errorf("GET %s: %d, contains the secret: %v", p, code, strings.Contains(b, secretValue))
		}
		if code, _ := c.apiGet(p, "wrong"); code != 401 {
			t.Errorf("GET %s with a wrong token: %d", p, code)
		}
		if code, _ := c.apiGet(p, ""); code != 401 {
			t.Errorf("GET %s without a token: %d", p, code)
		}
	}
	if st, err := os.Stat(c.key); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("master key: %v %v", st, err)
	}

	// Logs: written by the app, merged by the control plane.
	c.get("web", "/say?text=a-line-from-the-app")
	c.eventually(10*time.Second, "log line", func() bool { return strings.Contains(c.cli("logs", "web"), "a-line-from-the-app") })

	// Backup, then lose the control plane's disk.
	b := c.path("backup.tar")
	c.cli("backup", b)
	if x, _ := os.ReadFile(b); bytes.Contains(x, []byte(secretValue)) || len(x) == 0 {
		t.Error("the backup is empty or contains the secret in clear text")
	}
	c.server.signal(syscall.SIGTERM)
	c.must(os.Rename(c.path("server"), c.path("lost")))
	if out, err := c.run(c.dir, "", c.bin, "restore", b, "--data", c.path("server"), "--key-file", c.path("nokey")); err == nil {
		t.Errorf("restored without the key:\n%s", out)
	}
	c.cli("restore", b, "--data", c.path("server"), "--key-file", c.key)
	c.server.start()
	c.eventually(30*time.Second, "restored control plane", func() bool {
		if _, err := c.run(c.dir, "", c.bin, "apps"); err != nil {
			return false
		}
		return c.status("web").Healthy == 2
	})
	if b := c.get("web", "/env?name=API_KEY"); b != secretValue {
		t.Errorf("secret after the restore: %q", b)
	}
	c.mustRelease(d, "v2") // the repository came back too
	if c.get("web", "/") != "v2" || c.get("web", "/env?name=API_KEY") != secretValue {
		t.Error("a deploy after the restore did not work")
	}
}

func (c *cluster) token() string {
	b, _ := os.ReadFile(c.path("server", "admin.token"))
	return strings.TrimSpace(string(b))
}

func (c *cluster) apiGet(path, token string) (int, string) {
	c.t.Helper()
	req, err := http.NewRequest("GET", "http://"+c.api+path, nil)
	c.must(err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	c.must(err)
	defer resp.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	return resp.StatusCode, b.String()
}

func TestVolumeSurvivesReleasesAndCrashes(t *testing.T) {
	c := newCluster(t, 1)
	d := c.project("notes", "volumes:\n  - name: data\n    path: /data\n")
	c.mustRelease(d, "v1")
	if code, b, _ := c.request("PUT", "notes", "/data", "keep me"); code != 200 {
		t.Fatal(code, b)
	}
	// Another user of the machine cannot read it.
	file := c.path("agent0", "volumes", "notes", "data", "file")
	peek := exec.Command("cat", file)
	peek.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	if out, err := peek.CombinedOutput(); err == nil || !strings.Contains(string(out), "Permission denied") {
		t.Errorf("an ordinary user reads %s: %v %s", file, err, out)
	}
	c.mustRelease(d, "v2")
	if b := c.get("notes", "/data"); b != "keep me" {
		t.Errorf("after a deploy: %q", b)
	}
	old := c.settled("notes").Instances[0].ID
	_, _, _ = c.request("POST", "notes", "/exit", "")
	c.eventually(30*time.Second, "a replacement", func() bool {
		a := c.status("notes")
		return a.Healthy == 1 && a.Instances[0].ID != old
	})
	if a := c.status("notes"); !strings.Contains(a.LastCrash, "code 3") || !strings.Contains(a.LastCrash, "exit requested") {
		t.Errorf("last crash: %q", a.LastCrash)
	}
	c.answers("notes", "/data", "keep me")
	if out, err := c.run(c.dir, "", c.bin, "scale", "notes", "2"); err == nil || !strings.Contains(out, "volume") {
		t.Errorf("scaled an app with a volume: %v %s", err, out)
	}
}

func TestAutoscaleReactsToLoad(t *testing.T) {
	c := newCluster(t, 1)
	c.mustRelease(c.project("busy", "autoscale:\n  min: 1\n  max: 3\n  rps: 50\n"), "v1")
	if a := c.status("busy"); a.Replicas != 1 {
		t.Fatalf("starts with %d replicas", a.Replicas)
	}
	l := c.startLoad("busy", 12)
	c.eventually(100*time.Second, "more replicas", func() bool { a := c.status("busy"); return a.Replicas > 1 && a.Healthy > 1 })
	l.stop(t, "scaling up")
	a := c.status("busy")
	fmt.Printf("autoscaled to %d replicas at %.0f requests per second\n", a.Replicas, a.Rate)
}
