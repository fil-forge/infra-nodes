package blobsync

import (
	"fmt"
	"os"
	"syscall"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

const (
	service = "filone-blob-sync.service"
	timer   = "filone-blob-sync.timer"

	// A pass holds this lock from start to end. scripts/host/lib.sh's
	// fence_blob_sync takes the same one.
	lockFile  = "/run/fil-one/blob-sync.lock"
	fenceWait = 30 // seconds
)

// fenced keeps the lock Fence took for as long as the process lives.
var fenced *os.File

// takeLock takes the lock without waiting, and returns nil while another
// process holds it. Closing the file gives the lock up.
func takeLock(h *node.Host) (*os.File, error) {
	file, err := os.OpenFile(h.Path(lockFile), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	switch err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err {
	case nil:
		return file, nil
	case syscall.EWOULDBLOCK:
		file.Close()
		return nil, nil
	default:
		file.Close()
		return nil, fmt.Errorf("could not lock %s: %w", h.Path(lockFile), err)
	}
}

// Fence stops a pass in flight and keeps the next one out until this process
// ends. The claim calls it before it opens the apps gate: a pass mirrors the
// other machine's stores into this machine's, deletions included, so it must
// never run next to a Piri that writes to them.
func Fence(h *node.Host) error {
	// Its failure is not read: the lock is what keeps a pass out.
	_ = h.Systemd.Stop(service)
	for waited := 0; ; waited++ {
		file, err := takeLock(h)
		if err != nil {
			return err
		}
		if file != nil {
			fenced = file
			return nil
		}
		if waited >= fenceWait {
			return fmt.Errorf(`a blob sync pass still holds %[1]s, so the apps gate stays closed.
       'fuser -v %[1]s' names the process holding it.`, h.Path(lockFile))
		}
		h.Pause(1)
	}
}
