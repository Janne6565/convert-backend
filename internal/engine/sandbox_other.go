//go:build !linux

package engine

// restrict does nothing on a development machine.
func restrict(_, _ string) error { return nil }
