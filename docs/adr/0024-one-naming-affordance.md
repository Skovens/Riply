# One naming affordance: the naming position accepts verified matches only

The drive card used to expose two interfaces to the naming position: an inline free-text input (Save) that PUT a bare name and stored it as an unverified match — no provider, no TMDb data, no poster — and the thumbnail click into the seeded search modal, which stores a verified match through the same endpoint. The shallow interface was the most visible, so users typed into it and silently got an unverified name; the modal already owned the search seed and the query ladder, so the inline input was a second, worse interface to the same seam.

The inline input, its `drive.setName` command row and the bare-name decode branch of `PUT /api/drives/{index}/name` are deleted. The naming position has exactly one write path: a full match (provider + ext_id required, 400 otherwise) picked in the search modal, for drive rows and rip rows alike. The `ask_name` card renders the raw disc name plus one Search button — the same affordance rip rows always had. The modal's empty state says the disc keeps its raw name; there is deliberately no manual-name escape. If "name it without TMDb" turns out to be needed, re-add it inside the modal as an explicit escape, never as a second card affordance.

## Considered Options

- One affordance, modal-only (chosen) — every write verified; the renderer's `ask_name` case shrinks to a button; free text lives in the modal's own query box.
- Keep the input, route Enter through the modal — rejected: two entry points to maintain, and the box still looks like a form.
- Auto-open the modal on naming failure — rejected for now: it fights autorip, steals focus (the liveness banner must refuse reload while an input is focused), and two failing drives would fight over one modal.
