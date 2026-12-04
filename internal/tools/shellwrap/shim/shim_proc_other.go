//go:build !darwin && !linux

package shim

import "errors"

var errUnsupported = errors.New("the rtk shim runs only on darwin and linux")

func procParent(int) (int, string, error) { return 0, "", errUnsupported }

func procArgv(int) ([]string, error) { return nil, errUnsupported }

func execve(string, []string, []string) error { return errUnsupported }
