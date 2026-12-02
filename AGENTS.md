# AGENTS.md

ferretd coordinates workspaces, language tooling, execution, and debugging.
Ferret Core owns FQL and runtime semantics. Keep LSP, DAP, gRPC, and generated
protobuf types in their adapters. Preserve framed protocol stdout, observable
ordering, and error identity.

- Start with [architecture and package boundaries](docs/development/architecture.md).
  Follow the relevant guide for [daemon and protobuf](docs/development/daemon.md),
  [workspace](docs/development/workspace.md),
  [LSP and language](docs/development/language.md),
  [execution](docs/development/execution.md), or
  [DAP and debugging](docs/development/debugging.md).
- Use [engineering guidance](docs/development/engineering.md#go-design-and-api-ownership) for Go style,
  compatibility, and ownership rules. Use [verification](docs/development/engineering.md#verification)
  for check selection and the [release guide](docs/development/release.md) for
  generation and packaging.
- Use [REVIEW.md](REVIEW.md) to review the complete diff and record the evidence.

Current source and tests establish behavior. `go.mod`, `Makefile`, the Buf
configuration, and [CI](.github/workflows/ci.yml) own the applicable toolchain,
commands, and generated artifacts. Preserve the exact behavior of pinned
dependencies and exercise the owning adapter for changes at its boundary.
