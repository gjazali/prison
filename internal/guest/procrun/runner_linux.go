//go:build linux

package procrun

import (
	"errors"
	"os/exec"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Runner runs helper programs under a read lock so that the reaper cannot
// collect their exit status.
type Runner struct {
	reapLock sync.RWMutex

	ownedLock sync.Mutex
	owned     map[int]chan int
	unclaimed map[int]unclaimedExit
}

type unclaimedExit struct {
	code   int
	reaped time.Time
}

// unclaimedLifetime limits how long an unclaimed exit code stays in memory,
// because orphans that PID 1 adopts never get an owner.
const unclaimedLifetime = time.Minute

// StartOwned returns a channel for the exit code. Callers must not call
// `Wait` because the reaper collects the status. `Start` runs outside the
// reaper lock because a slow working directory can block it for a long time.
func (r *Runner) StartOwned(process *exec.Cmd) (<-chan int, error) {
	if err := process.Start(); err != nil {
		return nil, err
	}
	return r.register(process.Process.Pid), nil
}

func (r *Runner) register(pid int) <-chan int {
	exited := make(chan int, 1)
	r.ownedLock.Lock()
	defer r.ownedLock.Unlock()
	if early, found := r.unclaimed[pid]; found {
		delete(r.unclaimed, pid)
		exited <- early.code
		return exited
	}
	if r.owned == nil {
		r.owned = map[int]chan int{}
	}
	r.owned[pid] = exited
	return exited
}

// deliverExit keeps the code of an unknown child for a time because its
// owner can register after the reaper collects it.
func (r *Runner) deliverExit(pid, code int) {
	r.ownedLock.Lock()
	defer r.ownedLock.Unlock()
	if exited, found := r.owned[pid]; found {
		exited <- code
		delete(r.owned, pid)
		return
	}
	now := time.Now()
	if r.unclaimed == nil {
		r.unclaimed = map[int]unclaimedExit{}
	}
	for stale, entry := range r.unclaimed {
		if now.Sub(entry.reaped) > unclaimedLifetime {
			delete(r.unclaimed, stale)
		}
	}
	r.unclaimed[pid] = unclaimedExit{code: code, reaped: now}
}

func (r *Runner) exclusively(reap func()) {
	r.reapLock.Lock()
	defer r.reapLock.Unlock()
	reap()
}

// ReapChildren reaps all exited children under the reap lock, delivers exit
// codes to owned subprocesses, and reports whether `mainPID` exited.
func (r *Runner) ReapChildren(mainPID int) (int, bool) {
	code, done := 0, false
	r.exclusively(func() {
		ReapAll(func(pid, exit int) {
			if pid == mainPID {
				code, done = exit, true
			}
			r.deliverExit(pid, exit)
		})
	})
	return code, done
}

// ReapAll collects every waitable child process without blocking.
func ReapAll(onExit func(pid, code int)) {
	for {
		var status unix.WaitStatus
		pid, err := unix.Wait4(-1, &status, unix.WNOHANG, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || pid <= 0 {
			return
		}
		if onExit != nil {
			onExit(pid, exitCode(status))
		}
	}
}

func exitCode(status unix.WaitStatus) int {
	if status.Exited() {
		return status.ExitStatus()
	}
	if status.Signaled() {
		return 128 + int(status.Signal())
	}
	return 1
}
