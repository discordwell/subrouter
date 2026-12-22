package poolsim

import "math"

// flow is a network for the largest flow from source to sink, by Dinic's
// algorithm. Capacities are kept as whole billionths, so that no rounding can
// make an augmenting path out of nothing.
type flow struct {
	edges []flowEdge // each beside its reverse
	from  [][]int
	level []int
	next  []int
}

type flowEdge struct {
	to   int
	left int64
}

const (
	source = iota
	sink
	unit     = 1e9
	infinite = math.MaxInt64 / 4
)

func newFlow() *flow { return &flow{from: make([][]int, 2)} }

func (g *flow) node() int {
	g.from = append(g.from, nil)
	return len(g.from) - 1
}

func units(capacity float64) int64 {
	if math.IsInf(capacity, 1) {
		return infinite
	}
	return int64(math.Round(capacity * unit))
}

func (g *flow) edge(a, b int, capacity float64) int {
	g.edges = append(g.edges, flowEdge{b, units(capacity)}, flowEdge{a, 0})
	id := len(g.edges) - 2
	g.from[a], g.from[b] = append(g.from[a], id), append(g.from[b], id+1)
	return id
}

// widen adds capacity to an edge.
func (g *flow) widen(id int, capacity float64) {
	g.edges[id].left = min(infinite, g.edges[id].left+units(capacity))
}

// max pushes all that still fits and returns how much that was.
func (g *flow) max() float64 {
	total := int64(0)
	for g.layer() {
		g.next = make([]int, len(g.from))
		for {
			pushed := g.push(source, infinite)
			if pushed == 0 {
				break
			}
			total += pushed
		}
	}
	return float64(total) / unit
}

// layer numbers the nodes by their distance from the source, and reports
// whether the sink can be reached.
func (g *flow) layer() bool {
	g.level = make([]int, len(g.from))
	g.level[source] = 1
	queue := []int{source}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		for _, id := range g.from[n] {
			if e := g.edges[id]; e.left > 0 && g.level[e.to] == 0 {
				g.level[e.to] = g.level[n] + 1
				queue = append(queue, e.to)
			}
		}
	}
	return g.level[sink] > 0
}

func (g *flow) push(n int, most int64) int64 {
	if n == sink {
		return most
	}
	for ; g.next[n] < len(g.from[n]); g.next[n]++ {
		id := g.from[n][g.next[n]]
		e := g.edges[id]
		if e.left == 0 || g.level[e.to] != g.level[n]+1 {
			continue
		}
		if pushed := g.push(e.to, min(most, e.left)); pushed > 0 {
			g.edges[id].left -= pushed
			g.edges[id^1].left += pushed
			return pushed
		}
	}
	return 0
}
