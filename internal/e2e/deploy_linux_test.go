package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/api"
	"github.com/Diptyajeet/tiny-cloud/internal/testutil"
)

// TestExampleApps deploys every example with a plain "git push" and then a
// broken build.
func TestExampleApps(t *testing.T) {
	c := newCluster(t, 1)
	copyApp := func(kind string) string {
		d := c.path("hello-" + kind)
		c.must(os.CopyFS(d, os.DirFS(filepath.Join(testutil.ModuleRoot(t), "examples", kind))))
		c.git(d, "init", "-q", "-b", "main")
		out, err := c.run(d, "", c.bin, "init")
		if kind == "static" && err != nil {
			t.Fatalf("init: %v %s", err, out) // the only one without a tcloud.yaml
		}
		c.git(d, "config", "credential.http://"+c.api+".helper", "!'"+c.bin+"' git-credential")
		c.git(d, "add", "-A")
		c.git(d, "commit", "-q", "-m", "first")
		return d
	}
	t.Run("deploy", func(t *testing.T) {
		for kind, want := range map[string]string{"go": "Hello from Go", "node": "Hello from Node.js", "python": "Hello from Python", "static": "static site"} {
			t.Run(kind, func(t *testing.T) {
				t.Parallel()
				d := copyApp(kind)
				app := "hello-" + kind
				out, err := c.run(d, "", "git", "push", "http://"+c.api+"/git/"+app+".git", "main")
				if err != nil {
					t.Fatalf("push: %v\n%s", err, out)
				}
				if !strings.Contains(out, "Release 1 is live") {
					t.Fatalf("push output:\n%s", out)
				}
				if b := c.get(app, "/"); !strings.Contains(b, want) {
					t.Fatalf("answer: %q", b)
				}
				t.Log(out)
			})
		}
	})
	if t.Failed() {
		return
	}
	t.Run("broken build", func(t *testing.T) {
		d := c.path("hello-go")
		c.must(os.WriteFile(filepath.Join(d, "broken.go"), []byte("package main\n\nfunc broken() { return 1 }\n"), 0o644))
		c.git(d, "add", "-A")
		c.git(d, "commit", "-q", "-m", "broken")
		out, err := c.run(d, "", c.bin, "deploy")
		if err == nil || !strings.Contains(out, "DEPLOY FAILED") || !strings.Contains(out, "too many return values") {
			t.Fatalf("broken build: %v\n%s", err, out)
		}
		if b := c.get("hello-go", "/"); !strings.Contains(b, "release 1") {
			t.Fatalf("old release is gone: %q", b)
		}
		if a := c.status("hello-go"); a.Release != 1 || a.Healthy != 2 {
			t.Fatalf("status: %+v", a)
		}
	})
	t.Run("delete", func(t *testing.T) {
		c.cli("apps", "rm", "hello-static", "--yes")
		var apps []api.App
		c.json(&apps, "apps", "--json")
		if len(apps) != 3 {
			t.Fatalf("%d apps", len(apps))
		}
		c.eventually(15*time.Second, "the deleted app to disappear", func() bool {
			code, _, _ := c.request("GET", "hello-static", "/", "")
			return code == 404
		})
	})
}
