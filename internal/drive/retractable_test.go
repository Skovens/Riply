package drive

import "testing"

// The retractable flag is the Retract command's offer (GLOSSARY.md:
// Retract (a tray)): planted by an eject of ours, cleared by the disc's
// return or a successful retract, untouched by a hardware eject we never
// issued.
func TestRetractableLifecycle(t *testing.T) {
	s := New()
	s.ApplyEvent(DiscEvent{EventType: DriveDiscovered, Path: "/dev/sr0"})
	s.ApplyEvent(DiscEvent{EventType: DiscInserted, Path: "/dev/sr0", MediaSize: 1024})

	if d, ok := s.Snapshot("/dev/sr0"); !ok || d.Retractable {
		t.Fatalf("retractable = %v on a drive we never ejected, want false", d.Retractable)
	}

	s.MarkEjected("/dev/sr0")
	if d, ok := s.Snapshot("/dev/sr0"); !ok || !d.Retractable {
		t.Fatalf("retractable = %v after our eject, want true", d.Retractable)
	}

	s.MarkRetracted("/dev/sr0")
	if d, ok := s.Snapshot("/dev/sr0"); !ok || d.Retractable {
		t.Fatalf("retractable = %v after retract, want false", d.Retractable)
	}

	// A disc's return also ends the offer, planted again by the next eject.
	s.MarkEjected("/dev/sr0")
	s.ApplyEvent(DiscEvent{EventType: DiscInserted, Path: "/dev/sr0", MediaSize: 2048})
	if d, ok := s.Snapshot("/dev/sr0"); !ok || d.Retractable {
		t.Fatalf("retractable = %v after the disc returned, want false", d.Retractable)
	}
}
