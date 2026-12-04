package graph

import "context"

// Querier answers a Query; flow, hooks and memory depend on this, not on the implementation.
type Querier interface {
	Query(ctx context.Context, q Query) (Result, error)
}

// Resolver turns a target reference into a node.
type Resolver interface {
	Resolve(ctx context.Context, root, ref string) (Node, bool)
}
