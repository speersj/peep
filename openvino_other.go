//go:build !linux

package main

import "errors"

// newOVEngine is only implemented on Linux, where Intel's GPU runtime is.
func newOVEngine(string, []tile) (engine, error) {
	return nil, errors.New("GPU detection is only supported on Linux")
}
