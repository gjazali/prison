//go:build !linux

package procrun

import "sync"

// Runner runs helper programs under a read lock.
type Runner struct {
	reapLock sync.RWMutex
}
