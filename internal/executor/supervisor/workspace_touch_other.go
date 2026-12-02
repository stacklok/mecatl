//go:build !linux

package supervisor

func touchWorkspace(root string) error { return touchNamed(root) }
