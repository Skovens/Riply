package rip

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeRunner is the test adapter for the process seam: it scripts output
// lines and an exit status (or a start error), recording every argv so tests
// assert argument construction in Go instead of through shell scripts.
type fakeRunner struct {
	mu       sync.Mutex
	calls    [][]string
	lines    []string
	exit     error
	startErr error
}

func (f *fakeRunner) run(ctx context.Context, args []string) (<-chan procEvent, error) {
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.mu.Unlock()
	if f.startErr != nil {
		return nil, f.startErr
	}
	ch := make(chan procEvent, len(f.lines)+1)
	for _, l := range f.lines {
		ch <- procLine{text: l}
	}
	ch <- procDone{err: f.exit}
	close(ch)
	return ch, nil
}

// mkvCall returns the argv of the latest rip invocation — the one carrying
// "mkv" (the enumeration calls carry "disc:9999" instead).
func (f *fakeRunner) mkvCall() []string {
	for i := len(f.calls) - 1; i >= 0; i-- {
		for _, a := range f.calls[i] {
			if a == "mkv" {
				return f.calls[i]
			}
		}
	}
	return nil
}

// Rip must invoke makemkvcon with exactly the documented argv: robot-mode
// progress on stdout, --minlength only when configured, then the mkv job.
func TestRipArgumentConstruction(t *testing.T) {
	fr := &fakeRunner{lines: []string{`DRV:0,2,999,1,"Fake Drive","X","/dev/sr0"`}}
	m, _, _ := newMakeMKVWithRunner(nil, fr)
	if _, ok := interface{}(m).(MinLengthSetter); !ok {
		t.Fatal("makeMKV does not implement MinLengthSetter")
	}

	m.SetMinTitleLength(120)
	outDir := t.TempDir()
	for range m.Rip(context.Background(), "/dev/sr0", outDir, 0) {
	}
	args := fr.mkvCall()
	if args == nil {
		t.Fatal("rip never ran")
	}
	want := []string{"makemkvcon", "--progress=-stdout", "--minlength=120", "-r", "mkv", "disc:0", "all", outDir}
	if !slices.Equal(args, want) {
		t.Errorf("argv = %q, want %q", args, want)
	}

	// With minlength cleared the flag is omitted (MakeMKV's rip-everything
	// default).
	m.SetMinTitleLength(0)
	outDir2 := t.TempDir()
	for range m.Rip(context.Background(), "/dev/sr0", outDir2, 0) {
	}
	args = fr.mkvCall()
	want = []string{"makemkvcon", "--progress=-stdout", "-r", "mkv", "disc:0", "all", outDir2}
	if !slices.Equal(args, want) {
		t.Errorf("argv without minlength = %q, want %q", args, want)
	}
}

// A start failure (binary missing, exec error) must surface as a Failed
// event, not a silent or wedged rip. With the binary missing the index
// resolution fails first, so the failure arrives from the resolver.
func TestRipStartFailureIsFailedEvent(t *testing.T) {
	fr := &fakeRunner{startErr: errors.New("exec: not found")}
	m, _, _ := newMakeMKVWithRunner(nil, fr)

	var last Event
	for ev := range m.Rip(context.Background(), "/dev/sr0", t.TempDir(), 0) {
		last = ev
	}
	f, ok := last.(Failed)
	if !ok {
		t.Fatalf("last event = %T, want Failed", last)
	}
	if !strings.Contains(f.Message, "exec: not found") {
		t.Errorf("message = %q, want the underlying exec error", f.Message)
	}
}

// The real exec adapter: lines arrive as procLine events and the exit
// status rides the one procDone before close.
func TestExecRunnerLinesAndExit(t *testing.T) {
	script := writeFakeMakemkv(t, `echo 'MSG:1005,0,0,"MakeMKV v2.0.0 by www.makemkv.com"'
exit 0`)
	r := &execRunner{}
	events, err := r.run(context.Background(), []string{script, "-r", "info", "disc:0"})
	if err != nil {
		t.Fatalf("run = %v", err)
	}
	var got []string
	var runErr error
	for ev := range events {
		switch e := ev.(type) {
		case procLine:
			got = append(got, e.text)
		case procDone:
			runErr = e.err
		}
	}
	if runErr != nil {
		t.Fatalf("procDone = %v, want nil", runErr)
	}
	if len(got) != 1 || !strings.Contains(got[0], "MSG:1005") {
		t.Errorf("lines = %q, want the banner line", got)
	}
}

// The real exec adapter: a non-zero exit reaches procDone, not the caller's
// imagination.
func TestExecRunnerSurfacesExitCode(t *testing.T) {
	script := writeFakeMakemkv(t, `echo 'PRGV:0,1,1'; exit 7`)
	r := &execRunner{}
	events, err := r.run(context.Background(), []string{script, "-r", "info", "disc:0"})
	if err != nil {
		t.Fatalf("run = %v", err)
	}
	var runErr error
	for ev := range events {
		if done, ok := ev.(procDone); ok {
			runErr = done.err
		}
	}
	if runErr == nil {
		t.Fatal("procDone = nil, want the non-zero exit status")
	}
}

// Keep a real-process smoke proof that the seam's event channel survives a
// canceled context: the channel closes promptly.
func TestExecRunnerCancelClosesLines(t *testing.T) {
	script := writeFakeMakemkv(t, `echo 'MSG:1005,0,0,"MakeMKV v2.0.0 by www.makemkv.com"'; exec sleep 30`)
	r := &execRunner{}
	ctx, cancel := context.WithCancel(context.Background())
	events, err := r.run(ctx, []string{script, "-r", "info", "disc:0"})
	if err != nil {
		t.Fatalf("run = %v", err)
	}
	cancel()
	for range events {
	}
}

// Guard against regressions in the oversized-line guard the seam now owns.
func TestExecRunnerOversizedLineDrains(t *testing.T) {
	dir := t.TempDir()
	big := strings.Repeat("x", robotMaxLine+10)
	f := filepath.Join(dir, "fake")
	body := "printf '%s\\n' '" + big + "'\necho 'MSG:1005,0,0,\"MakeMKV v2.0.0\"'\n"
	if err := os.WriteFile(f, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &execRunner{}
	events, err := r.run(context.Background(), []string{f, "-r", "info", "disc:0"})
	if err != nil {
		t.Fatalf("run = %v", err)
	}
	var got []string
	for ev := range events {
		if line, ok := ev.(procLine); ok {
			got = append(got, line.text)
		}
	}
	if len(got) != 1 || !strings.Contains(got[0], "MSG:1005") {
		t.Errorf("lines = %d, want exactly the banner (oversized line discarded)", len(got))
	}
}
