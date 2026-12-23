package scheduler

import (
	"math/rand/v2"
	"testing"
)

func n(name string, freeMem int64, freeCPU float64, replicas int) Node {
	return Node{Name: name, Memory: 100, CPU: 4, FreeMemory: freeMem, FreeCPU: freeCPU, Replicas: replicas}
}

func TestPlace(t *testing.T) {
	for name, c := range map[string]struct {
		nodes []Node
		req   Request
		want  string
	}{
		"most free":            {[]Node{n("a", 50, 4, 0), n("b", 80, 4, 0)}, Request{Memory: 10}, "b"},
		"spread beats free":    {[]Node{n("a", 20, 4, 0), n("b", 90, 4, 1)}, Request{Memory: 10}, "a"},
		"memory filter":        {[]Node{n("a", 9, 4, 0), n("b", 10, 1, 5)}, Request{Memory: 10}, "b"},
		"cpu filter":           {[]Node{n("a", 90, .4, 0), n("b", 20, .5, 0)}, Request{Memory: 10, CPU: .5}, "b"},
		"scarce cpu avoided":   {[]Node{n("a", 90, .5, 0), n("b", 60, 3, 0)}, Request{Memory: 10, CPU: .5}, "b"},
		"tie goes to the name": {[]Node{n("b", 50, 4, 0), n("a", 50, 4, 0)}, Request{Memory: 10}, "a"},
		"pinned":               {[]Node{n("a", 90, 4, 0), n("b", 50, 4, 9)}, Request{Memory: 10, Node: "b"}, "b"},
		"pinned but full":      {[]Node{n("a", 90, 4, 0), n("b", 5, 4, 0)}, Request{Memory: 10, Node: "b"}, ""},
		"no nodes":             {nil, Request{}, ""},
	} {
		if got, ok := Place(c.nodes, c.req); got != c.want || ok != (c.want != "") {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestNeverOvercommits(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		nodes := make([]Node, 1+r.IntN(5))
		for i := range nodes {
			nodes[i] = n(string(rune('a'+i)), int64(r.IntN(100)), r.Float64()*4, 0)
		}
		for {
			q := Request{Memory: int64(1 + r.IntN(40)), CPU: r.Float64()}
			got, ok := Place(nodes, q)
			fits := false
			for i := range nodes {
				if nodes[i].FreeMemory >= q.Memory && nodes[i].FreeCPU >= q.CPU {
					fits = true
				}
				if ok && nodes[i].Name == got {
					nodes[i].FreeMemory -= q.Memory
					nodes[i].FreeCPU -= q.CPU
					if nodes[i].FreeMemory < 0 || nodes[i].FreeCPU < -1e-6 {
						t.Fatalf("overcommitted %+v", nodes[i])
					}
				}
			}
			if fits && !ok {
				t.Fatal("refused although a node had room")
			}
			if !ok {
				break
			}
		}
	}
}
