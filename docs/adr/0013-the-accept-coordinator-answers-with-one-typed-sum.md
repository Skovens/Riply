# ADR-0013: The accept coordinator answers with one typed sum

- **Status:** Accepted
- **Date:** 2026-12-12

## Context

ADR-0005 gave the coordinator a typed 7-value `Outcome` union, and ADR-0009
set the contract "err decides": a non-nil error was the answer and the
outcome was ignored. Three rules followed from that shape, and every caller
had to memorize them:

1. a non-nil `err` outranked the outcome — but `Handle` returned
   `OutcomeExecuted` alongside every refusal sentinel, so the outcome
   claimed "executed" while the error said otherwise;
2. `ExecuteQueued` was the documented exception — its completion-side
   caller read outcome and error together, where `OutcomeBlocked` also
   meant "the session errored inside the verb, skip the completion
   bookkeeping" while `OutcomeFailed` meant "dropped, proceed";
3. the reply mapper had to invent an error for a combination the union
   made representable but meaningless ("outcome arrived with no error and
   no result").

The union's meaning was conditional on a second return value — an
interface as complex as its implementation, with the invariants living in
doc comments.

## Decision

- **One sealed sum, no error return.** `accept.Result` is the whole answer
  of `Handle`, `ExecuteTitle` and `ExecuteQueued`:
  `Queued{Updated bool}`, `Moved{Result}`, `MovedTitles{Result}`,
  `Held{Err}`, `Blocked{Err}`, `Failed{Err}`, `Refused{Err}`,
  `NotQueued{}`. There is no `error` return to weigh a result against.
- **Refusals enter the sum.** The refusal sentinels (no naming suggestion,
  already accepted, rip failed, question pending, title not found) arrive
  as `Refused{Err}` — the coordinator's interface carries the whole
  taxonomy, ADR-0005's principle made literal. The sentinels stay
  `errors.Is`-able: every failure variant keeps the error chain intact, so
  `classify` (ADR-0007) and the one collision body (ADR-0009) work
  unchanged.
- **`Queued{Updated}` collapses the old `OutcomeQueued`/`OutcomeUpdated`
  pair** — the distinction was data the reply's message read, not a kind.
- **`Moved` / `MovedTitles` are separate variants** — the whole-rip and
  per-title moves carry different result types; a shared variant with an
  `any` payload would re-open the "what is in here under this kind"
  guessing the sum exists to kill.
- **`acceptOutcome(res)` remains the one `Result → Reply` mapping**
  (ADR-0009); its invented-error branch is unrepresentable and dies.
  `NotQueued` never crosses the reply seam. The completion-side switch
  (pipeline) reads `Blocked` as "skip the completion bookkeeping" — a rule
  the compiler now sees.
- **Behavior is unchanged**: same HTTP statuses, toasts, hold semantics,
  and completion bookkeeping. Tests were rewritten mechanically to the
  new shape, none deleted or narrowed.

## Consequences

- Adding an accept outcome means adding a variant and teaching its
  consumer — the compiler flags every switch that can now see it.
- "Err wins, ignore the outcome" no longer exists as a caller rule.
- ADR-0009's "the outcome crosses the seam once" is completed: the
  outcome is now a sum whose variants are each decodable without a second
  return value.
