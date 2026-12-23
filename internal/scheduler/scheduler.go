// Package scheduler decides which machine runs a container. It is a pure
// function of its arguments: the same input always gives the same answer.
package scheduler

// Node is a machine as the scheduler sees it. Free values already exclude
// everything assigned to the machine, including containers that are stopping.
type Node struct {
	Name       string
	Memory     int64 // total bytes
	CPU        float64
	FreeMemory int64
	FreeCPU    float64
	Replicas   int // containers of the same app
}

// Request is what the container needs.
type Request struct {
	Memory int64
	CPU    float64
	Node   string // when set, only this machine is acceptable
}

const epsilon = 1e-9 // cpu shares are sums of decimal fractions

// Place filters machines that lack room, then prefers the fewest replicas of
// the same app, then the most free capacity, then the lowest name.
func Place(nodes []Node, r Request) (string, bool) {
	best := -1
	for i, n := range nodes {
		if r.Node != "" && n.Name != r.Node || n.FreeMemory < r.Memory || n.FreeCPU+epsilon < r.CPU {
			continue
		}
		if best < 0 || better(n, nodes[best], r) {
			best = i
		}
	}
	if best < 0 {
		return "", false
	}
	return nodes[best].Name, true
}

func better(a, b Node, r Request) bool {
	if a.Replicas != b.Replicas {
		return a.Replicas < b.Replicas
	}
	if x, y := score(a, r), score(b, r); x != y {
		return x > y
	}
	return a.Name < b.Name
}

// score is the scarcer of the two resources after placement, so that a machine
// with much memory but no cpu left does not look attractive.
func score(n Node, r Request) float64 {
	return min(float64(n.FreeMemory-r.Memory)/float64(max(n.Memory, 1)), (n.FreeCPU-r.CPU)/max(n.CPU, epsilon))
}
