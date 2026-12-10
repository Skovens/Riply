# Coding Standards

Rules the reviewer enforces on diffs. Mechanical violations get deterministic checks; what lives here is the judgement-call residue no guardrail can substitute for.

## Green-check recipe

A new automated check (build, vet, lint, coverage, anything CI or a human runs to call a change green) goes into `scripts/check.sh` — never inline in a workflow YAML, never as prose in a steering file, never as a second script with its own copy of the recipe. Workflows and docs point at `check.sh`.

Why: the recipe's definition lives in one place so it cannot drift (this repo previously had three disagreeing copies of "green": `ci.yml`, `release.yml`, `AGENTS.md`). Adding a check to a workflow YAML directly reintroduces the drift.

Reviewer action: a diff that adds checks to `.github/workflows/*.yml`, inlines coverage/grep/awk logic in YAML, or re-states the check recipe in another file — push back, move the check into `scripts/check.sh`.
