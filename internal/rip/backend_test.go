package rip

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

func TestBackendClassification(t *testing.T) {
	cases := []struct {
		name    string
		command []string
		flatpak bool
		snap    bool
	}{
		{"native path", []string{"/usr/bin/makemkvcon"}, false, false},
		{"native PATH default", []string{"makemkvcon"}, false, false},
		{"flatpak run", []string{"flatpak", "run", "--command=makemkvcon", "com.makemkv.MakeMKV"}, true, false},
		{"flatpak binary abs path", []string{"/usr/bin/flatpak", "run", "--command=makemkvcon", "com.makemkv.MakeMKV"}, true, false},
		{"flatpak without run", []string{"flatpak", "info", "com.makemkv.MakeMKV"}, false, false},
		{"snap run", []string{"snap", "run", "makemkv.makemkvcon"}, false, true},
		{"snap abs path", []string{"/usr/bin/snap", "run", "makemkv.makemkvcon"}, false, true},
		{"snap without run", []string{"snap", "list", "makemkv"}, false, false},
		{"empty", nil, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsFlatpakCommand(c.command); got != c.flatpak {
				t.Errorf("IsFlatpakCommand(%q) = %v, want %v", c.command, got, c.flatpak)
			}
			if got := IsSnapCommand(c.command); got != c.snap {
				t.Errorf("IsSnapCommand(%q) = %v, want %v", c.command, got, c.snap)
			}
		})
	}
}

// The flatpak backend gets a per-run filesystem grant for the rip's output
// directory, inserted after "run" — the only position flatpak accepts its
// own options. Every other backend is returned unchanged, grants ignored,
// and the command slice itself is never mutated.
func TestBackendArgvGrants(t *testing.T) {
	command := []string{"flatpak", "run", "--command=makemkvcon", "com.makemkv.MakeMKV"}
	args := []string{"--progress=-stdout", "-r", "mkv", "disc:0", "all", "/tmp/riply/OUT_1"}

	got := backendArgv(command, args, "/tmp/riply/OUT_1")
	want := []string{
		"flatpak", "run",
		"--filesystem=/tmp/riply/OUT_1",
		"--command=makemkvcon", "com.makemkv.MakeMKV",
		"--progress=-stdout", "-r", "mkv", "disc:0", "all", "/tmp/riply/OUT_1",
	}
	if !slices.Equal(got, want) {
		t.Errorf("flatpak argv = %q, want %q", got, want)
	}
	if !slices.Equal(command, []string{"flatpak", "run", "--command=makemkvcon", "com.makemkv.MakeMKV"}) {
		t.Errorf("command slice mutated: %q", command)
	}

	// Native backends never get grants.
	native := []string{"/usr/bin/makemkvcon"}
	if got := backendArgv(native, args, "/tmp/riply/OUT_1"); !slices.Equal(got, append(slices.Clone(native), args...)) {
		t.Errorf("native argv = %q, want command+args", got)
	}

	// Flatpak info runs carry no grant dirs.
	if got := backendArgv(command, []string{"-r", "info", "disc:0"}); !slices.Equal(got, append(slices.Clone(command), "-r", "info", "disc:0")) {
		t.Errorf("grantless argv = %q, want command+args", got)
	}
}

// End to end through the rip path: a flatpak backend's mkv invocation
// carries the grant for the outDir the rip just created; the enumeration
// runs (info class) stay grantless.
func TestRipFlatpakGrantReachesRunner(t *testing.T) {
	fr := &fakeRunner{lines: []string{`DRV:0,2,999,1,"Fake Drive","X","/dev/sr0"`}}
	command := []string{"flatpak", "run", "--command=makemkvcon", "com.makemkv.MakeMKV"}
	m, res, _ := newMakeMKVWithRunner(command, fr)

	outDir := filepath.Join(t.TempDir(), "out")
	for range m.Rip(context.Background(), "/dev/sr0", outDir, 0) {
	}
	mkv := fr.mkvCall()
	if mkv == nil {
		t.Fatal("rip never ran")
	}
	grant := "--filesystem=" + outDir
	if !slices.Contains(mkv, grant) {
		t.Errorf("mkv argv %q lacks grant %q", mkv, grant)
	}
	if mkv[2] != grant {
		t.Errorf("grant position = %q, want right after \"run\"", mkv[2])
	}

	// Enumeration (info class) must not carry a grant.
	if _, err := res.GetDiscName(context.Background(), "/dev/sr0"); err != nil {
		t.Fatalf("GetDiscName: %v", err)
	}
	for _, call := range fr.calls {
		for _, a := range call {
			if a != "mkv" && len(a) > 11 && a[:11] == "--filesystem" {
				t.Errorf("info-class argv %q carries a grant", call)
			}
		}
	}
}
