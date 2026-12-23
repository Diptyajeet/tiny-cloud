package api

import (
	"crypto/tls"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/proxy"
	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
)

func TestReopen(t *testing.T) {
	dir := t.TempDir()
	o := Options{Dir: filepath.Join(dir, "data"), KeyFile: filepath.Join(dir, "key", "master.key"), ProxyDir: filepath.Join(dir, "proxy"),
		Settings: reconcile.Defaults(), Log: slog.New(slog.DiscardHandler)}
	s, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.update(func(c *reconcile.Controller, now time.Time) error { _, err := c.CreateApp("alive", now); return err }); err != nil {
		t.Fatal(err)
	}
	// "deleted" stands for an app whose removal was cut short by a crash.
	for _, k := range []string{"alive/TOKEN", "deleted/TOKEN"} {
		if err := s.db.Put(store.Secrets, k, s.box.Seal(k, []byte("value"))); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(o); err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	m, err := s.db.List(store.Secrets, "")
	if got := slices.Collect(maps.Keys(m)); err != nil || !slices.Equal(got, []string{"alive/TOKEN"}) {
		t.Errorf("secrets after a restart: %v %v", got, err)
	}
	if env, err := s.secretEnv("alive"); err != nil || !slices.Equal(env, []string{"TOKEN=value"}) {
		t.Errorf("%v %v", env, err)
	}
	id, err := os.ReadFile(filepath.Join(o.ProxyDir, proxy.IdentityFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tls.X509KeyPair(id, id); err != nil {
		t.Errorf("proxy identity: %v", err)
	}
}
