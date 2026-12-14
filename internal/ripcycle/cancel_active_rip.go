package ripcycle

import (
	"time"

	"riply/internal/logger"
	"riply/internal/ripressession"
)

// cancelActiveRip is the one cancel ritual both verbs share: the record is
// marked cancelled and its cancel func fires; when boundedWait is nonzero
// the caller blocks a bounded time for the rip goroutine's done channel —
// eject needs the drive idle before the physical eject, cancelRip does not.
// It touches no Cycle state, so it is a plain function. Verb-specific logs
// stay at the call sites.
func cancelActiveRip(sess *ripressession.Session, boundedWait time.Duration) {
	sess.MarkCancelled()
	if sess.Cancel != nil {
		sess.Cancel()
	}
	if boundedWait > 0 && sess.Done != nil {
		select {
		case <-sess.Done:
		case <-time.After(boundedWait):
			logger.Warn("Timed out waiting for rip to stop", "id", sess.ID, "drive_path", sess.DrivePath)
		}
	}
}
