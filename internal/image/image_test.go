package image

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseRef(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	for in, want := range map[string]string{
		"alpine":                       "registry-1.docker.io/library/alpine:latest",
		"alpine:3.20":                  "registry-1.docker.io/library/alpine:3.20",
		"grafana/grafana":              "registry-1.docker.io/grafana/grafana:latest",
		"docker.io/library/a@" + d:     "registry-1.docker.io/library/a@" + d,
		"ghcr.io/a/b:v1":               "ghcr.io/a/b:v1",
		"localhost:5000/x":             "localhost:5000/x:latest",
		"localhost:5000/x/y:1@" + d:    "localhost:5000/x/y:1@" + d,
		"public.ecr.aws/docker/x/y:12": "public.ecr.aws/docker/x/y:12",
	} {
		r, err := ParseRef(in)
		if err != nil || r.String() != want {
			t.Errorf("%s: got %v, %v; want %s", in, r, err, want)
		}
		if again, err := ParseRef(r.String()); err != nil || again != r {
			t.Errorf("%s does not round trip: %v %v", in, again, err)
		}
	}
	for _, bad := range []string{"", "UPPER", "a b", "../x", "a@sha256:12", "a:", "x/../y", "evil.com/a?b", "a@" + d + "/.."} {
		if r, err := ParseRef(bad); err == nil {
			t.Errorf("accepted %q as %v", bad, r)
		}
	}
}

type entry struct {
	tar.Header
	body string
}

func archive(t testing.TB, entries ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, e := range entries {
		h := e.Header
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Mode == 0 {
			h.Mode = 0o755
		}
		h.Size = int64(len(e.body))
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func reg(name, body string) entry { return entry{tar.Header{Name: name}, body} }
func dir(name string) entry       { return entry{tar.Header{Name: name, Typeflag: tar.TypeDir}, ""} }
func sym(name, to string) entry {
	return entry{tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: to}, ""}
}
func hard(name, to string) entry {
	return entry{tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: to}, ""}
}

// sandbox returns an unpack directory next to a file no archive may touch.
func sandbox(t testing.TB) (dst string, intact func() bool) {
	base := t.TempDir()
	dst = filepath.Join(base, "root")
	victim := filepath.Join(base, "victim")
	if err := errors.Join(os.Mkdir(dst, 0o755), os.WriteFile(victim, []byte("safe"), 0o644)); err != nil {
		t.Fatal(err)
	}
	return dst, func() bool {
		b, err := os.ReadFile(victim)
		ents, _ := os.ReadDir(base)
		return err == nil && string(b) == "safe" && len(ents) == 2
	}
}

func TestUnpackRejectsMaliciousArchives(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks on Windows needs a special privilege")
	}
	for name, es := range map[string][]entry{
		"dotdot":                    {reg("../victim", "x")},
		"hidden dotdot":             {reg("a/../../victim", "x")},
		"absolute":                  {reg("/victim", "x")},
		"relative symlink out":      {sym("l", "../victim")},
		"deep symlink out":          {dir("a"), sym("a/l", "../../victim")},
		"write through symlink":     {sym("l", "/"), reg("l/tmp/tcloud-victim", "x")},
		"symlink chain":             {dir("a"), sym("a/b", "/.."), reg("a/b/victim", "x")},
		"hard link out":             {hard("l", "../victim")},
		"hard link absolute":        {hard("l", "/etc/passwd")},
		"hard link through symlink": {sym("d", "/etc"), hard("l", "d/passwd")},
		"directory through symlink": {sym("d", "/tmp"), dir("d/tcloud-evil")},
		"root as file":              {reg(".", "x")},
		"empty link target":         {sym("l", "")},
		"file as parent":            {reg("f", "x"), reg("f/g", "x")},
	} {
		t.Run(name, func(t *testing.T) {
			dst, intact := sandbox(t)
			err := Unpack(bytes.NewReader(archive(t, es...)), dst, UnpackOptions{Shift: -1})
			if err == nil {
				t.Error("accepted")
			}
			if !intact() {
				t.Error("wrote outside the root")
			}
		})
	}
}

func TestUnpackReplacesInsteadOfWritingThrough(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks on Windows needs a special privilege")
	}
	dst, intact := sandbox(t)
	a := archive(t, reg("a", "one"), hard("b", "a"), reg("b", "two"), sym("c", "/etc/hostname"), reg("c", "three"))
	if err := Unpack(bytes.NewReader(a), dst, UnpackOptions{Shift: -1}); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{"a": "one", "b": "two", "c": "three"} {
		if b, _ := os.ReadFile(filepath.Join(dst, f)); string(b) != want {
			t.Errorf("%s contains %q, want %q", f, b, want)
		}
	}
	if !intact() {
		t.Error("wrote outside the root")
	}
}

func TestUnpackLimits(t *testing.T) {
	big := archive(t, reg("a", strings.Repeat("x", 1000)), reg("b", strings.Repeat("x", 1000)))
	for _, l := range []Limits{{Bytes: 1500}, {Files: 1}} {
		if err := Unpack(bytes.NewReader(big), t.TempDir(), UnpackOptions{Shift: -1, Limits: l}); !errors.Is(err, errUnsafe) {
			t.Errorf("%+v: %v", l, err)
		}
	}
	if err := Unpack(bytes.NewReader(big), t.TempDir(), UnpackOptions{Shift: -1, Limits: Limits{2000, 2}}); err != nil {
		t.Error(err)
	}
}

func FuzzUnpack(f *testing.F) {
	f.Add(archive(f, reg("a", "x"), dir("d"), hard("d/h", "a")))
	f.Add(archive(f, sym("l", "/"), reg("l/etc/x", "x")))
	f.Add(archive(f, reg(".wh.x", ""), reg("d/.wh..wh..opq", "")))
	f.Fuzz(func(t *testing.T, b []byte) {
		dst, intact := sandbox(t)
		_ = Unpack(bytes.NewReader(b), dst, UnpackOptions{Shift: -1, Limits: Limits{1 << 20, 100}})
		if !intact() {
			t.Fatal("wrote outside the root")
		}
	})
}

func FuzzParseManifest(f *testing.F) {
	d := "sha256:" + strings.Repeat("a", 64)
	f.Add([]byte(`{"schemaVersion":2,"config":{"digest":"` + d + `"},"layers":[{"mediaType":"x.tar","digest":"` + d + `"}]}`))
	f.Add([]byte(`{"schemaVersion":2,"manifests":[{"digest":"` + d + `","platform":{"os":"linux","architecture":"amd64"}}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := ParseManifest(b)
		if err != nil {
			return
		}
		_, _ = m.Select("amd64")
		for _, l := range append(m.Layers, m.Manifests...) {
			if l.Digest.Validate() != nil || l.Size < 0 {
				t.Fatalf("invalid descriptor accepted: %+v", l)
			}
		}
	})
}

// fakeRegistry serves one two-layer image behind token authentication.
type fakeRegistry struct {
	*httptest.Server
	blobs    map[string][]byte
	index    []byte
	requests int
}

func gz(b []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	_, _ = w.Write(b)
	_ = w.Close()
	return out.Bytes()
}

func newRegistry(t *testing.T) *fakeRegistry {
	r := &fakeRegistry{blobs: map[string][]byte{}}
	put := func(b []byte) Descriptor {
		r.blobs[string(DigestOf(b))] = b
		return Descriptor{Digest: DigestOf(b), Size: int64(len(b))}
	}
	var cfg Config
	cfg.OS, cfg.Architecture = "linux", "amd64"
	m := Manifest{SchemaVersion: 2, MediaType: mtOCIManifest}
	for _, l := range [][]byte{archive(t, reg("base", "1")), archive(t, reg("top", "2"))} {
		d := put(gz(l))
		d.MediaType = "application/vnd.oci.image.layer.v1.tar+gzip"
		m.Layers = append(m.Layers, d)
		cfg.RootFS.DiffIDs = append(cfg.RootFS.DiffIDs, DigestOf(l))
	}
	cb, _ := json.Marshal(cfg)
	m.Config = put(cb)
	mb, _ := json.Marshal(map[string]any{"schemaVersion": 2, "config": m.Config, "layers": m.Layers})
	child := put(mb)
	child.Platform = &Platform{OS: "linux", Architecture: "amd64"}
	r.index, _ = json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []Descriptor{child}})
	r.blobs[string(DigestOf(r.index))] = r.index
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.requests++
		if q.URL.Path == "/token" {
			if q.URL.Query().Get("scope") != "repository:app:pull" {
				t.Errorf("scope %q", q.URL.Query().Get("scope"))
			}
			fmt.Fprint(w, `{"token":"T"}`)
			return
		}
		if q.Header.Get("Authorization") != "Bearer T" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+r.URL+`/token",service="s"`)
			w.WriteHeader(401)
			return
		}
		id := q.URL.Path[strings.LastIndexByte(q.URL.Path, '/')+1:]
		b := r.blobs[id]
		if id == "latest" {
			b = r.index
		}
		if b == nil {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *fakeRegistry) name() string { return strings.TrimPrefix(r.URL, "http://") + "/app" }

func TestPull(t *testing.T) {
	r := newRegistry(t)
	s, err := NewStore(t.TempDir(), "amd64", -1, &Client{})
	if err != nil {
		t.Fatal(err)
	}
	quiet := func(string) {}
	img, err := s.Pull(context.Background(), r.name(), quiet)
	if err != nil {
		t.Fatal(err)
	}
	p := s.LayerPaths(img)
	if len(p) != 2 || !exists(filepath.Join(p[0], "top")) || !exists(filepath.Join(p[1], "base")) {
		t.Errorf("layers in the wrong order: %v", p)
	}
	n := r.requests
	if _, err := s.Pull(context.Background(), img.Ref, quiet); err != nil || r.requests != n {
		t.Errorf("a pinned local image went to the network (%d requests, %v)", r.requests-n, err)
	}
	if n, err := s.GC(Usage{Images: []string{img.Ref}}); n != 0 || err != nil {
		t.Errorf("GC removed %d used layers, %v", n, err)
	}
	if n, err := s.GC(Usage{Layers: img.Layers[:1]}); n != 1 || err != nil {
		t.Errorf("GC removed %d layers, want 1; %v", n, err)
	}
	arm, _ := NewStore(t.TempDir(), "arm64", -1, &Client{})
	if _, err := arm.Pull(context.Background(), r.name(), quiet); err == nil || !strings.Contains(err.Error(), "linux/amd64") {
		t.Errorf("wrong architecture: %v", err)
	}
}

func TestPullDetectsTampering(t *testing.T) {
	kinds := map[string]func([]byte) bool{
		"layer":  isGzip,
		"config": func(b []byte) bool { return bytes.Contains(b, []byte("diff_ids")) },
		"child":  func(b []byte) bool { return bytes.Contains(b, []byte(`"layers"`)) },
	}
	for name, match := range kinds {
		t.Run(name, func(t *testing.T) {
			r := newRegistry(t)
			for d, b := range r.blobs {
				if match(b) {
					c := bytes.Clone(b)
					c[len(c)-9] ^= 1
					r.blobs[d] = c
				}
			}
			dir := t.TempDir()
			s, _ := NewStore(dir, "amd64", -1, &Client{})
			_, err := s.Pull(context.Background(), r.name(), func(string) {})
			if err == nil {
				t.Fatal("tampered content accepted")
			}
			for _, d := range []string{"images", "tmp"} {
				if ents, _ := os.ReadDir(filepath.Join(dir, d)); len(ents) != 0 {
					t.Errorf("%s not empty after failure", d)
				}
			}
			if name == "layer" {
				if ents, _ := os.ReadDir(filepath.Join(dir, "layers")); len(ents) != 0 {
					t.Error("unverified layer stored")
				}
			}
		})
	}
}

func TestAddAppVerifiesDigest(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "amd64", -1, &Client{})
	b := gz(archive(t, reg("server", "x")))
	open := func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
	if _, err := s.AddApp(context.Background(), DigestOf([]byte("other")), "app", open); !errors.Is(err, errDigest) {
		t.Errorf("wrong digest: %v", err)
	}
	id, err := s.AddApp(context.Background(), DigestOf(b), "app", open)
	if err != nil || !exists(filepath.Join(s.LayerPath(id), "app", "server")) {
		t.Errorf("%s %v", id, err)
	}
}
