//go:build !linux

package guest

import "sync"

// commandRunner runs helper programs under a read lock.
type commandRunner struct {
	reapLock sync.RWMutex
}
