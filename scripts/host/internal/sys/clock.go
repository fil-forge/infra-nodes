package sys

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// Clock is the time a command reads and waits on. A test makes waits instant.
type Clock interface {
	Now() time.Time
	Sleep(d time.Duration)
}

// RealClock is the wall clock.
type RealClock struct{}

// Now is time.Now.
func (RealClock) Now() time.Time { return time.Now() }

// Sleep is time.Sleep.
func (RealClock) Sleep(d time.Duration) { time.Sleep(d) }

// Locker takes the advisory locks that serialise deploys, the VPN and the
// backups.
type Locker interface {
	// Lock takes an exclusive lock on path, creating it, waiting up to wait
	// (zero: try once), and returns the function that releases it. ErrLocked
	// means another holder kept it the whole time.
	Lock(path string, wait time.Duration) (unlock func(), err error)
}

// ErrLocked is a lock another process held past the wait.
var ErrLocked = errors.New("lock held by another process")

// FlockLocker takes flock(2) locks, the kind flock(1) takes, so a Go command
// and a remaining shell caller of flock(1) contend for the same lock.
type FlockLocker struct {
	Clock Clock
	// Files maps the lock path under a test root; nil uses it as given.
	Files *Files
}

// Lock opens path for writing, truncating it as `exec 9>path` does, and
// retries a non-blocking flock until wait runs out.
func (l *FlockLocker) Lock(path string, wait time.Duration) (func(), error) {
	if l.Files != nil {
		path = l.Files.Path(path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	deadline := l.Clock.Now().Add(wait)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		if !l.Clock.Now().Before(deadline) {
			f.Close()
			return nil, ErrLocked
		}
		l.Clock.Sleep(100 * time.Millisecond)
	}
}
