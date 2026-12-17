package rip

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- makemkvcon execution-path tests (#103) ---

func TestRipCancellationClosesChannel(t *testing.T) {
	script := writeFakeMakemkv(t, `echo 'MSG:1005,0,0,"MakeMKV v2.0.0 by www.makemkv.com"'; exec sleep 30`)
	m, _, _ := NewMakeMKV([]string{script})

	ctx, cancel := context.WithCancel(context.Background())
	ch := m.Rip(ctx, "/dev/sr0", t.TempDir(), 0)
	time.Sleep(300 * time.Millisecond) // let makemkvcon start
	cancel()

	deadline := time.After(1 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return // channel closed: clean cancel
			}
		case <-deadline:
			t.Fatal("progress channel not closed within 1s of cancellation")
		}
	}
}

// Non-zero exit code must surface as a Failed event, not a silent success.
func TestRipNonZeroExitIsError(t *testing.T) {
	script := writeFakeMakemkv(t, `echo 'PRGV:0,1,1'; exit 7`)
	m, _, _ := NewMakeMKV([]string{script})

	var sawError bool
	for ev := range m.Rip(context.Background(), "/dev/sr0", t.TempDir(), 0) {
		if _, ok := ev.(Failed); ok {
			sawError = true
		}
	}
	if !sawError {
		t.Error("non-zero exit did not produce a Failed event")
	}
}

// RIPLY_MAKEMKV_LOG captures the raw robot-mode lines of the info run.
func TestRawCaptureWritesRobotLines(t *testing.T) {
	capture := filepath.Join(t.TempDir(), "capture.log")
	t.Setenv("RIPLY_MAKEMKV_LOG", capture)

	// The enumeration branch carries the banner too: the capture must see
	// the robot-mode lines of whichever info-class invocation ran.
	script := writeFakeMakemkv(t, `echo 'DRV:0,2,999,1,"Fake Drive","X","/dev/sr0"'
echo 'MSG:1005,0,0,"MakeMKV v2.0.0 by www.makemkv.com"'`)
	_, res, _ := NewMakeMKV([]string{script})
	res.GetDiscName(context.Background(), "/dev/sr0")

	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("raw capture not written: %v", err)
	}
	if !strings.Contains(string(data), "MSG:1005") {
		t.Errorf("capture missing MSG line: %s", data)
	}
}
