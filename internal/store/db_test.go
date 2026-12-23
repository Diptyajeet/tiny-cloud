package store

import (
	"encoding/binary"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestSaveLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "db")
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("second server: %v", err)
	}
	s := NewState()
	s.Meta.Version = 7
	s.Apps["a"] = &App{Name: "a", Replicas: 2, CreatedAt: time.Unix(5, 0).UTC()}
	s.Apps["b"] = &App{Name: "b"}
	s.Nodes["n"] = &Node{Name: "n", Memory: 5}
	s.Meta.Routes["a"] = []Backend{{ID: "x", Port: 1}}
	if err := d.Save(s); err != nil {
		t.Fatal(err)
	}
	delete(s.Apps, "b")
	s.Apps["a"].Replicas = 3
	if err := d.Save(s); err != nil {
		t.Fatal(err)
	}
	d.Close()
	d, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.Load()
	if err != nil || !reflect.DeepEqual(got, s) {
		t.Errorf("got %+v, %v", got, err)
	}
	if err := d.b.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(schemaBucket).Put(versionKey, binary.BigEndian.AppendUint64(nil, 99))
	}); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if _, err := Open(p); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Errorf("future schema: %v", err)
	}
}

func TestKeyValues(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, k := range []string{"a/x", "a/y", "ab/z"} {
		if err := d.Put(Secrets, k, []byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	if m, _ := d.List(Secrets, "a/"); len(m) != 2 {
		t.Errorf("list: %v", m)
	}
	first, _ := d.Delete(Secrets, "a/x")
	second, _ := d.Delete(Secrets, "a/x")
	if !first || second {
		t.Error("a one-time value can be taken twice")
	}
}
