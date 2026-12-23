package sim

import (
	"flag"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

var (
	seedFlag  = flag.Int64("seed", -1, "replay a single seed and print its history")
	seedsFlag = flag.Int("seeds", 200, "number of seeds to run")
	fromFlag  = flag.Uint64("from", 0, "first seed")
)

func TestSeeds(t *testing.T) {
	if *seedFlag >= 0 {
		log, err := Run(uint64(*seedFlag))
		t.Log("\n" + strings.Join(log, "\n"))
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	var next, failed atomic.Uint64
	next.Store(*fromFlag)
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for {
				seed := next.Add(1) - 1
				if seed >= *fromFlag+uint64(*seedsFlag) || failed.Load() >= 5 {
					return
				}
				if _, err := Run(seed); err != nil {
					failed.Add(1)
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	t.Logf("%d seeds, %d failed", *seedsFlag, failed.Load())
}

func TestReplayIsExact(t *testing.T) {
	for _, seed := range []uint64{1, 2, 4} {
		a, _ := Run(seed)
		b, _ := Run(seed)
		if !reflect.DeepEqual(a, b) || len(a) < 10 {
			t.Errorf("seed %d gave two different histories", seed)
		}
	}
}
