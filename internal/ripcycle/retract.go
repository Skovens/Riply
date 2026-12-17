package ripcycle

import (
	"context"

	"riply/internal/logger"
)

// retract closes the tray the last Eject opened (GLOSSARY.md: Retract
// (a tray)). The offer rides the drive state — set by the Eject command
// and the auto-eject path, cleared when the disc returns or by a
// successful Retract — so a Retract on a drive with no eject of ours
// outstanding is refused, never guessed. No rip can be running: the
// offer only exists on a disc-less drive.
func (c *Cycle) retract(ctx context.Context, drivePath string) (Reply, error) {
	d, ok := c.scanner.Snapshot(drivePath)
	if !ok {
		return nil, ErrNotFound
	}
	if !d.Retractable {
		return nil, ErrNotRetractable
	}

	logger.Info("Retract", "drive_path", drivePath, "operation", "retract")
	if err := c.ripper.Retract(ctx, drivePath); err != nil {
		logger.Error("Retract failed", "drive_path", drivePath, "error", err)
		return nil, err
	}
	c.scanner.MarkRetracted(drivePath)
	return Done{}, nil
}
