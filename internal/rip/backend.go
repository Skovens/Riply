package rip

import (
	"path/filepath"
)

// The backend command is the configured argv that launches makemkvcon —
// "makemkvcon" on PATH by default, or a wrapper for a packaged MakeMKV
// (flatpak run --command=… com.makemkv.MakeMKV, snap run makemkv.makemkvcon).
// It is distribution, not version: every channel ships the same robot-mode
// CLI, so the runner stays a dumb executor of argv[0] + args and only these
// helpers know what a wrapper needs.

// IsFlatpakCommand reports whether cmd launches makemkvcon through
// "flatpak run". Flatpak places its own options before the app id, so
// per-run runtime grants must be inserted right after the "run" element.
func IsFlatpakCommand(cmd []string) bool {
	return len(cmd) > 1 && filepath.Base(cmd[0]) == "flatpak" && cmd[1] == "run"
}

// IsSnapCommand reports whether cmd launches makemkvcon through "snap run".
// The snap is strictly confined: it can read $HOME (home plug) and optical
// drives, but /tmp is private to the snap, so a rip output directory
// outside $HOME is unreachable.
func IsSnapCommand(cmd []string) bool {
	return len(cmd) > 1 && filepath.Base(cmd[0]) == "snap" && cmd[1] == "run"
}

// backendArgv assembles the full argv for one makemkvcon invocation: the
// configured backend command, then makemkvcon's own args. For the flatpak
// backend, grantDirs become per-run filesystem grants (--filesystem=…)
// inserted after "run" — the sandbox otherwise lets the app write only
// ~/.MakeMKV and xdg-videos, which no rip output ever lives in. Per-run
// grants keep this in Riply's hands: no user flatpak override needed, and
// a live temp_dir change takes effect on the next rip. Non-flatpak
// backends are returned unchanged.
func backendArgv(command, args []string, grantDirs ...string) []string {
	argv := make([]string, 0, len(command)+len(args)+2*len(grantDirs))
	argv = append(argv, command...)
	if IsFlatpakCommand(command) && len(grantDirs) > 0 {
		granted := argv[:2:2]
		for _, dir := range grantDirs {
			granted = append(granted, "--filesystem="+dir)
		}
		argv = append(granted, command[2:]...)
	}
	return append(argv, args...)
}
