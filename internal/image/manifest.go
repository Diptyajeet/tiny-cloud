package image

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	mtDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	mtDockerIndex    = "application/vnd.docker.distribution.manifest.list.v2+json"
	mtOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	mtOCIIndex       = "application/vnd.oci.image.index.v1+json"

	maxManifest = 4 << 20
	maxConfig   = 8 << 20
	maxLayers   = 127
	maxBlob     = 4 << 30
)

// Descriptor points at a blob or manifest by content.
type Descriptor struct {
	MediaType string    `json:"mediaType"`
	Digest    Digest    `json:"digest"`
	Size      int64     `json:"size"`
	Platform  *Platform `json:"platform,omitempty"`
}

// Platform is the machine type an image was built for.
type Platform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant,omitempty"`
}

// Manifest is either an index (Manifests) or a single image (Config, Layers).
type Manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Manifests     []Descriptor `json:"manifests"`
	Config        Descriptor   `json:"config"`
	Layers        []Descriptor `json:"layers"`
}

// IsIndex reports whether the manifest lists other manifests.
func (m *Manifest) IsIndex() bool { return len(m.Manifests) > 0 }

func (d Descriptor) validate(maxSize int64) error {
	if err := d.Digest.Validate(); err != nil {
		return err
	}
	if d.Size < 0 || d.Size > maxSize {
		return fmt.Errorf("blob size %d is out of range", d.Size)
	}
	return nil
}

// ParseManifest decodes and validates untrusted manifest bytes.
func ParseManifest(b []byte) (*Manifest, error) {
	if len(b) > maxManifest {
		return nil, errors.New("manifest is too large")
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if m.SchemaVersion != 2 {
		return nil, fmt.Errorf("manifest schema version %d is not supported", m.SchemaVersion)
	}
	// A document that is both could mean different things to different tools.
	if m.IsIndex() == (m.Config.Digest != "") {
		return nil, errors.New("manifest must be either an index or an image")
	}
	for _, d := range m.Manifests {
		if err := d.validate(maxManifest); err != nil {
			return nil, err
		}
	}
	if m.IsIndex() {
		return &m, nil
	}
	if err := m.Config.validate(maxConfig); err != nil {
		return nil, err
	}
	if len(m.Layers) == 0 || len(m.Layers) > maxLayers {
		return nil, fmt.Errorf("image has %d layers, supported are 1 to %d", len(m.Layers), maxLayers)
	}
	for _, l := range m.Layers {
		if err := l.validate(maxBlob); err != nil {
			return nil, err
		}
		if !strings.HasSuffix(l.MediaType, "gzip") && !strings.HasSuffix(l.MediaType, ".tar") {
			return nil, fmt.Errorf("layer type %.80q is not supported (only gzip and plain tar)", l.MediaType)
		}
	}
	return &m, nil
}

// Select picks the manifest for a Linux architecture.
func (m *Manifest) Select(arch string) (Descriptor, error) {
	var seen []string
	for _, d := range m.Manifests {
		if d.Platform == nil {
			continue
		}
		if d.Platform.OS == "linux" && d.Platform.Architecture == arch {
			return d, nil
		}
		seen = append(seen, d.Platform.OS+"/"+d.Platform.Architecture)
	}
	return Descriptor{}, fmt.Errorf("image has no linux/%s version (available: %s)", arch, strings.Join(seen, ", "))
}

// Config is the part of an image configuration the runtime uses.
type Config struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Config       struct {
		User       string   `json:"User"`
		Env        []string `json:"Env"`
		Entrypoint []string `json:"Entrypoint"`
		Cmd        []string `json:"Cmd"`
		WorkingDir string   `json:"WorkingDir"`
	} `json:"config"`
	RootFS struct {
		DiffIDs []Digest `json:"diff_ids"`
	} `json:"rootfs"`
}

// ParseConfig decodes an image configuration with the given number of layers.
func ParseConfig(b []byte, layers int) (*Config, error) {
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("image config: %w", err)
	}
	if len(c.RootFS.DiffIDs) != layers {
		return nil, fmt.Errorf("image config lists %d layers, manifest %d", len(c.RootFS.DiffIDs), layers)
	}
	for _, d := range c.RootFS.DiffIDs {
		if err := d.Validate(); err != nil {
			return nil, err
		}
	}
	return &c, nil
}
