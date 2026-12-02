# Reviewing changes

## Review the change

- Inspect the complete diff, including new and generated files. For docs-only
  changes, check links, anchors, command examples, and `git diff --check`.
- For behavior changes, inspect ownership, compatibility, failure paths, and the
  tests that exercise the touched contract. Fix material findings and rerun
  checks affected by the fix.
- Use a fresh independent review when compatibility, lifecycle, security, or
  unresolved uncertainty makes a change material. Use the trusted base's
  policy for that review. Carry forward unresolved findings and reassess the
  scope and evidence after about three unresolved review rounds.

## Checks by risk

- **Adapter compatibility.** Check protocol-pure stdout, coordinates, capability
  negotiation, retained source, and ordering at the affected adapter. Use the
  [language](docs/development/language.md) or [debugging](docs/development/debugging.md)
  contract for the behavior under review.
- **Debugger and runtime lifecycle.** For paging, inspect bounded reads,
  stop-scoped handles, stale results, and queued or active cancellation. For
  runtime changes, check selected backend, ownership, and shutdown. Qualify the
  affected native or Wire path.

## Report evidence

Record the candidate revision, review policy revision when applicable, affected
contract, exact commands and environment, and the observed outcomes. Separate
passes, failures, empty selections, skips, blocked checks, and checks that did
not run. A successful package exit cannot prove that a named test ran. For
significant performance changes, include comparable baseline and candidate
measurements. Follow the [local verification guide](docs/development/engineering.md#verification).

## Detailed implementation checklist

Every coding task ends with a design and style review after implementation and
initial validation. Review changed and directly adjacent code as though reviewing
another engineer's pull request; for non-trivial work, inspect the complete diff
as one coherent change.
