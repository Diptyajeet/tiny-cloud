package atomicfile

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestReadersNeverSeeAMixture(t *testing.T) {
	name := filepath.Join(t.TempDir(), "f")
	a, b := bytes.Repeat([]byte("a"), 64<<10), bytes.Repeat([]byte("b"), 32<<10)
	if err := Write(name, a, 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			got, err := os.ReadFile(name)
			if err == nil && !bytes.Equal(got, a) && !bytes.Equal(got, b) {
				t.Errorf("read %d bytes that were never written", len(got))
				return
			}
		}
	})
	for i := range 50 {
		// Windows refuses to replace a file while somebody reads it; the old
		// content has to stay intact then.
		_ = Write(name, [][]byte{a, b}[i%2], 0o600)
	}
	close(stop)
	wg.Wait()
}
