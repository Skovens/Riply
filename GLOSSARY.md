# Glossary

## Existing (title)

A media file found on disk (in `movies_dir` / `tv_shows_dir`) by a library scan that Riply never ripped itself. Stored as a library entry with source "scan". Contrast with **Ripped (title)**.

## Ripped (title)

A title that entered the library because Riply ripped the disc and moved the output file. Stored as a library entry with source "rip". Contrast with **Existing (title)**.

## Missing (entry)

A library entry whose `output_path` file no longer exists on disk at scan time. The entry is kept, flagged missing.

## Accept (a rip)

Moving a completed rip's files into the library under a chosen naming match. The moved files are recorded as Ripped (title) entries. A drive-level accept happens before or without a rip and only fixes the naming position; the Accept itself always happens on a rip that has finished writing.

## Queued accept

An Accept recorded while the rip is still running. It is held on the rip session and executed automatically once the rip completes, using the match and TV position recorded at queue time.

## Rip session (record)

The in-memory record of one rip, from start through accept: what is ripping, its progress, its naming match, its per-title list, and any Queued accept. Lives in `internal/ripressession`; the record guards itself — every mutation goes through a method that takes the record's own lock. The Accept state machine around it lives in `internal/accept`.
