//go:build !unix

package devices

import (
	"errors"
	"os"
)

func lockRegistry(string) (*os.File, error) {
	return nil, errors.New("pairing registry requires Unix advisory file locking")
}
