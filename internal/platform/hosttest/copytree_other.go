//go:build !darwin

package hosttest

import "errors"

func cloneTree(string, string) error { return errors.ErrUnsupported }
