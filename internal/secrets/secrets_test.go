package secrets

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestBox(t *testing.T) {
	p := filepath.Join(t.TempDir(), "k", "master.key")
	if err := Create(p); err != nil {
		t.Fatal(err)
	}
	if Create(p) == nil {
		t.Error("an existing key was replaced")
	}
	b, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	c := b.Seal("app/TOKEN", []byte("hunter2"))
	if bytes.Contains(c, []byte("hunter2")) {
		t.Error("not encrypted")
	}
	if bytes.Equal(c, b.Seal("app/TOKEN", []byte("hunter2"))) {
		t.Error("nonce reused")
	}
	if got, err := b.Open("app/TOKEN", c); err != nil || string(got) != "hunter2" {
		t.Errorf("%q %v", got, err)
	}
	if _, err := b.Open("other/TOKEN", c); err == nil {
		t.Error("ciphertext accepted under another name")
	}
	c[len(c)-1] ^= 1
	if _, err := b.Open("app/TOKEN", c); err == nil {
		t.Error("tampered ciphertext accepted")
	}
	q := filepath.Join(t.TempDir(), "other")
	_ = Create(q)
	o, _ := Load(q)
	if _, err := o.Open("app/TOKEN", b.Seal("app/TOKEN", nil)); err == nil {
		t.Error("wrong key accepted")
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(p, 0o644)
		if _, err := Load(p); err == nil {
			t.Error("world-readable key accepted")
		}
	}
}
