package image

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

var imageLimits = Limits{Bytes: 8 << 30, Files: 1 << 20}

// Image is a pulled image, ready to run.
type Image struct {
	Ref    string   `json:"ref"` // pinned to a digest
	Layers []string `json:"layers"`
	Config Config   `json:"config"`
}

// Store keeps unpacked layers, one directory per layer, shared by all images.
//
//	layers/<id>/        finished layers
//	images/<hash>.json  which layers make up an image
//	tmp/                work in progress, deleted at start
type Store struct {
	dir    string
	arch   string
	shift  int
	client *Client
	use    sync.RWMutex // held for reading while layers are being used
	mu     sync.Mutex
	busy   map[string]*sync.Mutex
}

// NewStore opens a store. shift is the host id of container root.
func NewStore(dir, arch string, shift int, c *Client) (*Store, error) {
	if err := os.RemoveAll(filepath.Join(dir, "tmp")); err != nil {
		return nil, err
	}
	for _, d := range []string{"", "layers", "images", "tmp"} {
		p := filepath.Join(dir, d)
		if err := os.MkdirAll(p, 0o711); err != nil {
			return nil, err
		}
		if err := os.Chmod(p, 0o711); err != nil {
			return nil, err
		}
	}
	return &Store{dir: dir, arch: arch, shift: shift, client: c, busy: map[string]*sync.Mutex{}}, nil
}

// Hold blocks garbage collection until the returned function is called. Hold
// it from Pull until the container that uses the layers has been created.
func (s *Store) Hold() (release func()) { s.use.RLock(); return s.use.RUnlock }

// LayerPath returns the directory of a layer.
func (s *Store) LayerPath(id string) string { return filepath.Join(s.dir, "layers", id) }

func (s *Store) imageFile(ref string) string {
	return filepath.Join(s.dir, "images", DigestOf([]byte(ref)).Hex()+".json")
}

func (s *Store) lock(id string) (unlock func()) {
	s.mu.Lock()
	m := s.busy[id]
	if m == nil {
		m = new(sync.Mutex)
		s.busy[id] = m
	}
	s.mu.Unlock()
	m.Lock()
	return m.Unlock
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// Pull makes an image available and reports what it does through progress. An
// image pinned by digest that is already present needs no network.
func (s *Store) Pull(ctx context.Context, name string, progress func(string)) (*Image, error) {
	ref, err := ParseRef(name)
	if err != nil {
		return nil, err
	}
	if ref.Digest != "" {
		if img, ok := s.load(ref.String()); ok {
			return img, nil
		}
	}
	progress("Pulling " + name)
	src, digest, m, cfg, err := s.client.Resolve(ctx, ref, s.arch)
	if err != nil {
		return nil, fmt.Errorf("pull %s: %w", name, err)
	}
	pinned := ref.Pin(digest).String()
	if img, ok := s.load(pinned); ok {
		return img, nil
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i, l := range m.Layers {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			diff := cfg.RootFS.DiffIDs[i]
			err := retry(ctx, func() error {
				return s.add(ctx, diff.Hex(), diff, UnpackOptions{Shift: s.shift, Whiteouts: true, Limits: imageLimits},
					func() (io.ReadCloser, error) { return s.client.Blob(ctx, src, l) })
			})
			if err != nil {
				cancel(fmt.Errorf("layer %d of %s: %w", i+1, name, err))
			}
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	img := &Image{Ref: pinned, Config: *cfg}
	for _, d := range cfg.RootFS.DiffIDs {
		img.Layers = append(img.Layers, d.Hex())
	}
	b, err := json.Marshal(img)
	if err != nil {
		return nil, err
	}
	tmp := filepath.Join(s.dir, "tmp", DigestOf(b).Hex())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return nil, err
	}
	progress(fmt.Sprintf("Pulled %s (%d layers)", name, len(img.Layers)))
	return img, os.Rename(tmp, s.imageFile(pinned))
}

func (s *Store) load(pinned string) (*Image, bool) {
	b, err := os.ReadFile(s.imageFile(pinned))
	if err != nil {
		return nil, false
	}
	var img Image
	if json.Unmarshal(b, &img) != nil || img.Ref != pinned {
		return nil, false
	}
	for _, l := range img.Layers {
		if !exists(s.LayerPath(l)) {
			return nil, false
		}
	}
	return &img, true
}

// AddApp stores an app's build output as a layer below prefix. d is the digest
// of the compressed archive.
func (s *Store) AddApp(ctx context.Context, d Digest, prefix string, open func() (io.ReadCloser, error)) (id string, err error) {
	if err := d.Validate(); err != nil {
		return "", err
	}
	id = "app-" + d.Hex()
	return id, s.add(ctx, id, "", UnpackOptions{Prefix: prefix, Shift: s.shift, Limits: Limits{Bytes: 2 << 30, Files: 500000}},
		func() (io.ReadCloser, error) {
			rc, err := open()
			if err != nil {
				return nil, err
			}
			return struct {
				io.Reader
				io.Closer
			}{NewVerifier(rc, d, -1), rc}, nil
		})
}

// add unpacks a layer into tmp and renames it only after every digest has been
// checked, so layers/ never holds partial or unverified content.
func (s *Store) add(ctx context.Context, id string, diff Digest, o UnpackOptions, open func() (io.ReadCloser, error)) (err error) {
	defer s.lock(id)()
	if exists(s.LayerPath(id)) {
		return nil
	}
	rc, err := open()
	if err != nil {
		return err
	}
	defer rc.Close()
	tmp, err := os.MkdirTemp(filepath.Join(s.dir, "tmp"), "layer-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	if o.Shift >= 0 {
		if err := os.Chown(tmp, o.Shift, o.Shift); err != nil {
			return err
		}
	}
	br := bufio.NewReaderSize(rc, 1<<16)
	var r io.Reader = br
	if magic, _ := br.Peek(2); isGzip(magic) {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		r = zr
	}
	if diff != "" {
		r = NewVerifier(r, diff, -1)
	}
	if err := Unpack(r, tmp, o); err != nil {
		return err
	}
	// Drain, so that the verifier of the compressed stream reaches its EOF.
	if _, err := io.Copy(io.Discard, br); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := syncDir(tmp); err != nil {
		return err
	}
	return os.Rename(tmp, s.LayerPath(id))
}

// Usage says what garbage collection has to keep.
type Usage struct {
	Images []string // pinned references
	Layers []string // layer ids, for example of running containers
}

// GC deletes images and layers nobody uses and returns how many layers went.
func (s *Store) GC(keep Usage) (removed int, err error) {
	s.use.Lock()
	defer s.use.Unlock()
	layers := map[string]bool{}
	for _, l := range keep.Layers {
		layers[l] = true
	}
	files, err := os.ReadDir(filepath.Join(s.dir, "images"))
	if err != nil {
		return 0, err
	}
	for _, f := range files {
		p := filepath.Join(s.dir, "images", f.Name())
		b, err := os.ReadFile(p)
		if err != nil {
			return 0, err
		}
		var img Image
		if json.Unmarshal(b, &img) == nil && slices.Contains(keep.Images, img.Ref) {
			for _, l := range img.Layers {
				layers[l] = true
			}
			continue
		}
		if err := os.Remove(p); err != nil {
			return 0, err
		}
	}
	dirs, err := os.ReadDir(filepath.Join(s.dir, "layers"))
	if err != nil {
		return 0, err
	}
	for _, d := range dirs {
		if layers[d.Name()] {
			continue
		}
		// Rename first: a crash half way must not leave a partial layer.
		tmp := filepath.Join(s.dir, "tmp", "gc-"+d.Name())
		if err := os.Rename(s.LayerPath(d.Name()), tmp); err != nil {
			return removed, err
		}
		if err := os.RemoveAll(tmp); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// LayerPaths returns overlayfs order: the top layer first.
func (s *Store) LayerPaths(img *Image, app ...string) []string {
	var out []string
	for _, l := range slices.Backward(append(slices.Clone(img.Layers), app...)) {
		if p := s.LayerPath(l); !slices.Contains(out, p) { // identical layers can repeat
			out = append(out, p)
		}
	}
	return out
}

// Command combines the image's entrypoint with its default command.
func (i *Image) Command() []string {
	return append(slices.Clone(i.Config.Config.Entrypoint), i.Config.Config.Cmd...)
}

// ShortRef drops the digest for display.
func ShortRef(ref string) string { s, _, _ := strings.Cut(ref, "@"); return s }
