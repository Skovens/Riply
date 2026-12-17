# Two-stage rip completion: the drive frees at rip end, the accept publishes in the background

The Rip cycle's completion used to run the queued accept inline, *then* transition the drive and auto-eject — an ordering accident of `completeRip`'s linear body, not a decision. The accept needs nothing from the drive (files are temp-staged; the move is pure path work), yet the drive stayed `ripping` — tray closed, next disc unwelcome — for the whole copy to the library, minutes for a Blu-ray. We split the completion into two stages: **disc finished**, synchronous (drive transition to complete → `rip_complete` → auto-eject), and **rip publishing**, asynchronous (the queued accept, per session, per the existing accept lock). The drive frees the moment the rip finishes writing; the transfer continues in the background.

`rip_complete` therefore means "the rip is complete, its files are safely staged", not "the files are in the library" — the landing stays what `rip_accepted` means. The card's rip-progress overlay clears at disc end and the transfer bar takes over from the record's Transfer slot (see ADR-0023's snapshot-carried pattern).

## Considered Options

- Keeping the accept before release and only fixing the display: rejected — it left the drive hostage to network speed, which was the user-visible complaint.
- Gating eject on the transfer's first chunk or on accept success: rejected — it reintroduces the wait for the common case to guard a rare one.

## Consequences

- Transfer failure can now occur after the disc is ejected. Accepted knowingly: the failed accept parks on the rip session like a Collision hold, and a Retry command re-enters the accept state machine from the temp staging dir (ADR-0010's one-question invariant, ADR-0013's typed sum).
- ADR-0021 holds unchanged: `rip_complete` publishes at the `MarkRipEnded` mutation site, now inside the disc-finished stage.
- ADR-0018 is unaffected: a next disc's MakeMKV info run serializes behind others as before.
- Tests that pinned eject-after-accept (autorip eject assertions) move with the eject; the wire golden is re-checked where event order shifted.
