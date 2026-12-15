---
status: accepted
date: 2026-12-15
---

# A pull request merged by hand ends its run `done`

## Context and Problem Statement

A person can merge a run's pull request and close its node while nobody holds the run's lease. The sweep then finds a live run on a closed node. It used to mark every such run `failed` unless the run's own completing patch had landed, and then close the branch, so work that was merged read as work that failed ([#100](https://github.com/steading-ai/mill/issues/100)).

What should the ledger say about a run a person finished, and what should the sweep do when the forge cannot tell it whether that happened?

## Decision Drivers

- Nothing mill does on its own corrects a wrong `done` or `failed`, and failing a run also closes its branch
- The forge knows what merged; skift and the ledger do not
- Every reader of a run's status already knows what `done` means
- A branch name outlives a run: restarts and people reuse it

## Considered Options

1. Mark it `done`, and wait when the forge cannot answer
2. A new terminal status for a run finished by a person
3. Keep `failed`, with a better reason
4. Mark it `done` when the forge says so, and `failed` when the forge cannot answer

## Decision Outcome

Chosen option: **mark it `done`, and wait when the forge cannot answer**. The sweep asks about the pull request the run recorded, by its number. If that merged, the run is `done`, and its pull request and branch are left alone. If the forge cannot say, the sweep records a `failure` finding, leaves the run as it was, and asks again on the next pass ([Ledger §Sweep](../ledger.md#sweep)).

This widens what `done` means. It no longer implies that mill completed the node. It does not break [ADR-005](005-skift-first-store-second.md): the node is already closed in skift when the sweep writes, so the ledger still says nothing about the node that skift has not made true. The node may have been dropped rather than completed, and a merged pull request makes the run `done` either way.

### Consequences

- **Good**: Merging by hand is an ordinary way to finish a run, not a failure to explain afterwards.
- **Good**: A forge outage cannot turn delivered work into a failed run with a deleted branch.
- **Bad**: A run whose forge can never answer stays live for good. Putting back a `vcs_url` or a credential ends it. A deleted repository or pull request has no way out.
- **Bad**: `mill status` does not show who finished the run. The empty `complete_request_id` is the only mark.
- **Neutral**: The sweep does not check which branch the pull request was merged into. One a person retargeted and merged elsewhere counts as merged.

## Rejected Options

### A new terminal status

- **Good**: A glance tells a run a person finished from one mill finished.
- **Bad**: Every reader of the status, in mill and outside it, has to learn a value that means the same as `done` for what they do next. Worth revisiting if people need the difference at a glance.

### Keep `failed`, with a better reason

- **Good**: No change to what `done` means.
- **Bad**: The status is what people and tools count. A reason does not stop merged work being counted as failed.

### `failed` when the forge cannot answer

- **Good**: No run stays live for good.
- **Bad**: It guesses, and only a person's `mill rerun` undoes the guess. One expired token would fail every delivered run the sweep reached.

## More Information

Related: [ADR-004](004-evidence-closes-steps.md), since the forge's answer is evidence and a person's closing the node is not, and [ADR-009](009-auto-merge-always.md), which leaves what may merge to the repository.
