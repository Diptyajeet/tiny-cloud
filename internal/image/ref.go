// Package image pulls OCI and Docker images and stores their layers as
// directories that overlayfs can stack.
package image

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// Digest is a "sha256:<hex>" content address.
type Digest string

var digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// Validate rejects anything but a lower-case SHA-256 digest, so a digest can
// always be used in a path.
func (d Digest) Validate() error {
	if !digestRE.MatchString(string(d)) {
		return fmt.Errorf("invalid digest %.80q", string(d))
	}
	return nil
}

// Hex returns the part after "sha256:".
func (d Digest) Hex() string { return strings.TrimPrefix(string(d), "sha256:") }

// DigestOf hashes b.
func DigestOf(b []byte) Digest {
	h := sha256.Sum256(b)
	return Digest("sha256:" + hex.EncodeToString(h[:]))
}

// Ref names an image in a registry.
type Ref struct {
	Host   string // for example registry-1.docker.io
	Repo   string // for example library/alpine
	Tag    string
	Digest Digest // wins over Tag when set
}

var (
	hostRE = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?(:[0-9]{1,5})?$`)
	repoRE = regexp.MustCompile(`^[a-z0-9]+(?:[._-]+[a-z0-9]+)*(?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)*$`)
	tagRE  = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
)

const dockerHub = "registry-1.docker.io"

// ParseRef understands the short names Docker users expect.
func ParseRef(s string) (Ref, error) {
	bad := func() (Ref, error) { return Ref{}, fmt.Errorf("invalid image name %.200q", s) }
	var r Ref
	name, dig, hasDigest := strings.Cut(s, "@")
	if hasDigest {
		r.Digest = Digest(dig)
		if r.Digest.Validate() != nil {
			return bad()
		}
	}
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		name, r.Tag = name[:i], name[i+1:]
		if !tagRE.MatchString(r.Tag) {
			return bad()
		}
	}
	first, rest, ok := strings.Cut(name, "/")
	if ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.Host, r.Repo = first, rest
	} else {
		r.Host, r.Repo = "docker.io", name
	}
	if r.Host == "docker.io" || r.Host == "index.docker.io" {
		r.Host = dockerHub
		if !strings.Contains(r.Repo, "/") {
			r.Repo = "library/" + r.Repo
		}
	}
	if !hostRE.MatchString(r.Host) || !repoRE.MatchString(r.Repo) || len(r.Repo) > 255 {
		return bad()
	}
	if r.Tag == "" && r.Digest == "" {
		r.Tag = "latest"
	}
	return r, nil
}

func (r Ref) String() string {
	s := r.Host + "/" + r.Repo
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + string(r.Digest)
	}
	return s
}

// Pin returns the reference fixed to one digest.
func (r Ref) Pin(d Digest) Ref { r.Digest = d; return r }

func (r Ref) version() string {
	if r.Digest != "" {
		return string(r.Digest)
	}
	return r.Tag
}
