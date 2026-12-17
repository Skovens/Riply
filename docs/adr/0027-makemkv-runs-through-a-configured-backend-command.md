# MakeMKV runs through a configured backend command

Riply must work with the three ways Linux users get makemkvcon — a native
binary on PATH (source build, PPA, distro package), the Flathub flatpak
(`flatpak run --command=makemkvcon com.makemkv.MakeMKV`), and the community
snap (`snap run makemkv.makemkvcon`) — and the packaged ones cannot be
launched with a bare executable path: both need a wrapper prefix, and the
flatpak sandbox can write only `~/.MakeMKV` and `xdg-videos` unless granted.
So `makemkv_path` (a single path) becomes `makemkv_command` — the configured
argv that launches makemkvcon, the **MakeMKV backend** — and Riply itself
inserts a per-run `flatpak run --filesystem=<rip outDir>` grant for the flatpak
backend, so no user `flatpak override` is ever needed. A channel enum
(native/flatpak/snap + app id) was rejected: it hard-codes today's packaging
into Go and puts wrapper knowledge in the server, while a generic argv
expresses any wrapper for free. When the configured backend is snap, startup
warns that `temp_dir` must be under `$HOME` (a snap's `/tmp` is private);
when makemkvcon is missing and a packaged MakeMKV is installed but
unconfigured, Riply logs the exact `makemkv_command` snippet instead of
offering its source-build installer — and never switches channels on its own:
the backend changes rip behavior on real hardware, so that decision belongs
to the user via settings. The backend is restart-only, like `http_port`.
