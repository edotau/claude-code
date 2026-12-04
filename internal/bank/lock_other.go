//go:build !unix

package bank

import "context"

// lockBank is a no-op where flock is missing; writers there are not serialized.
func lockBank(context.Context, string) (func(), error) { return func() {}, nil }
