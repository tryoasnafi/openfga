package typesystem

import (
	"fmt"
	"strings"
	"sync"

	"github.com/openfga/language/pkg/go/graph"
)

// typeRelation keys the index by type and relation without joining them into
// `type#relation`, so lookups do not allocate.
type typeRelation struct{ typ, relation string }

// reachIndex answers TypeSystem.PathExists with a bit test. Each source node gets a bitset row of
// the nodes it reaches, filled on first use. A type's row also covers its public wildcard, because
// PathExists for `user:anne` accepts a path from `user` or from `user:*`. Safe for concurrent use.
type reachIndex struct {
	adj       [][]int32              // successors per node, edges pointing from user to relation
	nodes     map[typeRelation]int32 // {type, ""} is the type node, {type, relation} the relation node
	wildcards map[string]int32       // `user:*` node, keyed by `user`
	rows      []reachRow             // reachable set per source node
}

type reachRow struct {
	once sync.Once
	bits []uint64
}

// newReachIndex needs edges that point from users toward the relations they reach, which is
// how attachGraphs stores the graph.
func newReachIndex(g *graph.AuthorizationModelGraph) *reachIndex {
	it := g.Nodes()
	r := &reachIndex{
		adj:       make([][]int32, it.Len()),
		nodes:     make(map[typeRelation]int32, it.Len()),
		wildcards: make(map[string]int32),
		rows:      make([]reachRow, it.Len()),
	}

	indexByID := make(map[int64]int32, it.Len())
	for it.Next() {
		i := int32(len(indexByID))
		indexByID[it.Node().ID()] = i

		node, ok := it.Node().(*graph.AuthorizationModelNode)
		if !ok {
			continue
		}
		switch label := node.Label(); node.NodeType() {
		case graph.SpecificType:
			r.nodes[typeRelation{label, ""}] = i
		case graph.SpecificTypeWildcard:
			r.wildcards[strings.TrimSuffix(label, ":*")] = i
		case graph.SpecificTypeAndRelation:
			typ, relation, _ := strings.Cut(label, "#")
			r.nodes[typeRelation{typ, relation}] = i
		}
	}

	for id, from := range indexByID {
		successors := g.From(id)
		for successors.Next() {
			r.adj[from] = append(r.adj[from], indexByID[successors.Node().ID()])
		}
	}

	return r
}

// pathExists takes the user's type and relation as tuple.ToUserParts returns them, so an empty
// userRelation means a plain user or `user:*`. A node missing from the model returns an error
// wrapping graph.ErrQueryingGraph, as the graph search did.
func (r *reachIndex) pathExists(userType, userRelation, objectType, relation string) (bool, error) {
	from, ok := r.nodes[typeRelation{userType, userRelation}]
	if !ok {
		label := userType
		if userRelation != "" {
			label = userType + "#" + userRelation
		}
		return false, nodeNotFound(label)
	}

	to, ok := r.nodes[typeRelation{objectType, relation}]
	if !ok || relation == "" {
		return false, nodeNotFound(objectType + "#" + relation)
	}

	row := &r.rows[from]
	row.once.Do(func() {
		row.bits = make([]uint64, (len(r.rows)+63)/64)
		queue := make([]int32, 0, 64)
		visit := func(n int32) {
			if !hasBit(row.bits, n) {
				row.bits[n>>6] |= 1 << (uint(n) & 63)
				queue = append(queue, n)
			}
		}

		visit(from)
		if wildcard, ok := r.wildcards[userType]; ok && userRelation == "" {
			visit(wildcard)
		}
		// An index loop, because visit appends to queue during the walk.
		for i := 0; i < len(queue); i++ {
			for _, next := range r.adj[queue[i]] {
				visit(next)
			}
		}
	})

	return hasBit(row.bits, to), nil
}

func nodeNotFound(label string) error {
	return fmt.Errorf("%w: node with label %s not found", graph.ErrQueryingGraph, label)
}

func hasBit(bits []uint64, n int32) bool {
	return bits[n>>6]&(1<<(uint(n)&63)) != 0
}
