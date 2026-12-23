package store

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	bolt "go.etcd.io/bbolt"
)

// SchemaVersion is the layout written by this program.
const SchemaVersion = 1

// migrations[i] upgrades a database from version i to i+1.
var migrations = []func(*bolt.Tx) error{
	func(tx *bolt.Tx) error { // 0 -> 1: a new, empty database
		for _, b := range append(append([]string{}, stateBuckets...), Secrets, Tokens, Keys) {
			if _, err := tx.CreateBucketIfNotExists([]byte(b)); err != nil {
				return err
			}
		}
		return nil
	},
}

// Buckets for values that are not part of State.
const (
	Secrets = "secrets" // app/NAME -> ciphertext
	Tokens  = "tokens"  // hashes of API and join tokens
	Keys    = "keys"    // certificate authority; its private key is encrypted
)

var (
	stateBuckets = []string{"meta", "apps", "releases", "deploys", "instances", "nodes"}
	schemaBucket = []byte("schema")
	versionKey   = []byte("version")
)

// DB is a transactional file. Every Save is fsynced before it returns.
type DB struct {
	b    *bolt.DB
	last map[string][]byte // encoded state as stored, to write only differences
}

// Open opens or creates a database and upgrades it if necessary.
func Open(path string) (*DB, error) {
	b, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 3 * time.Second})
	if err != nil {
		if errors.Is(err, bolt.ErrTimeout) {
			return nil, fmt.Errorf("%s is in use by another tcloud server", path)
		}
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if err := b.Update(migrate); err != nil {
		b.Close()
		return nil, err
	}
	return &DB{b: b, last: map[string][]byte{}}, nil
}

func migrate(tx *bolt.Tx) error {
	s, err := tx.CreateBucketIfNotExists(schemaBucket)
	if err != nil {
		return err
	}
	var v uint64
	if b := s.Get(versionKey); len(b) == 8 {
		v = binary.BigEndian.Uint64(b)
	}
	if v > SchemaVersion {
		return fmt.Errorf("database has schema version %d, this program only knows %d: install a newer tcloud", v, SchemaVersion)
	}
	for ; v < SchemaVersion; v++ {
		if err := migrations[v](tx); err != nil {
			return fmt.Errorf("upgrade schema from version %d: %w", v, err)
		}
	}
	return s.Put(versionKey, binary.BigEndian.AppendUint64(nil, v))
}

// Close closes the file.
func (d *DB) Close() error { return d.b.Close() }

func encode(s *State) (map[string][]byte, error) {
	out := map[string][]byte{}
	var firstErr error
	put := func(bucket, key string, v any) {
		b, err := json.Marshal(v)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		out[bucket+"\x00"+key] = b
	}
	put("meta", "meta", s.Meta)
	for k, v := range s.Apps {
		put("apps", k, v)
	}
	for k, v := range s.Releases {
		put("releases", k, v)
	}
	for k, v := range s.Deploys {
		put("deploys", k, v)
	}
	for k, v := range s.Instances {
		put("instances", k, v)
	}
	for k, v := range s.Nodes {
		put("nodes", k, v)
	}
	return out, firstErr
}

// Save writes everything that differs from the last Save or Load in a single
// transaction: after a crash either all of it is there or none.
func (d *DB) Save(s *State) error {
	next, err := encode(s)
	if err != nil {
		return err
	}
	split := func(k string) (*[]byte, []byte) {
		i := bytes.IndexByte([]byte(k), 0)
		b := []byte(k[:i])
		return &b, []byte(k[i+1:])
	}
	same := len(next) == len(d.last)
	for k, v := range next {
		same = same && bytes.Equal(v, d.last[k])
	}
	if same {
		return nil
	}
	err = d.b.Update(func(tx *bolt.Tx) error {
		for k, v := range next {
			if !bytes.Equal(v, d.last[k]) {
				b, key := split(k)
				if err := tx.Bucket(*b).Put(key, v); err != nil {
					return err
				}
			}
		}
		for k := range d.last {
			if _, ok := next[k]; !ok {
				b, key := split(k)
				if err := tx.Bucket(*b).Delete(key); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err == nil {
		d.last = next
	}
	return err
}

func load[T any](tx *bolt.Tx, bucket string, into map[string]*T) error {
	return tx.Bucket([]byte(bucket)).ForEach(func(k, v []byte) error {
		x := new(T)
		if err := json.Unmarshal(v, x); err != nil {
			return fmt.Errorf("%s %s: %w", bucket, k, err)
		}
		into[string(k)] = x
		return nil
	})
}

// Load reads the whole state.
func (d *DB) Load() (*State, error) {
	s := NewState()
	err := d.b.View(func(tx *bolt.Tx) error {
		if b := tx.Bucket([]byte("meta")).Get([]byte("meta")); b != nil {
			if err := json.Unmarshal(b, &s.Meta); err != nil {
				return err
			}
		}
		return errors.Join(load(tx, "apps", s.Apps), load(tx, "releases", s.Releases), load(tx, "deploys", s.Deploys),
			load(tx, "instances", s.Instances), load(tx, "nodes", s.Nodes))
	})
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	if s.Meta.Routes == nil {
		s.Meta.Routes = Routes{}
	}
	d.last, err = encode(s)
	return s, err
}

// Get returns a value, or nil when it does not exist.
func (d *DB) Get(bucket, key string) (v []byte, err error) {
	err = d.b.View(func(tx *bolt.Tx) error {
		v = bytes.Clone(tx.Bucket([]byte(bucket)).Get([]byte(key)))
		return nil
	})
	return v, err
}

// Put stores a value.
func (d *DB) Put(bucket, key string, v []byte) error {
	return d.b.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte(bucket)).Put([]byte(key), v) })
}

// Delete removes a value and reports whether it was there. Of two callers that
// race for one key exactly one is told true.
func (d *DB) Delete(bucket, key string) (existed bool, err error) {
	err = d.b.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucket))
		existed = b.Get([]byte(key)) != nil
		return b.Delete([]byte(key))
	})
	return existed, err
}

// List returns all pairs whose key starts with prefix.
func (d *DB) List(bucket, prefix string) (map[string][]byte, error) {
	out := map[string][]byte{}
	err := d.b.View(func(tx *bolt.Tx) error {
		c := tx.Bucket([]byte(bucket)).Cursor()
		for k, v := c.Seek([]byte(prefix)); k != nil && bytes.HasPrefix(k, []byte(prefix)); k, v = c.Next() {
			out[string(k)] = bytes.Clone(v)
		}
		return nil
	})
	return out, err
}

// Snapshot writes a consistent copy of the database while it stays in use.
func (d *DB) Snapshot(size func(int64) error, w io.Writer) error {
	return d.b.View(func(tx *bolt.Tx) error {
		if err := size(tx.Size()); err != nil {
			return err
		}
		_, err := tx.WriteTo(w)
		return err
	})
}
