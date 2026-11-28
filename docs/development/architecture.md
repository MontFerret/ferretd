# Development Architecture

`ferretd` is a long-running coordinator for Ferret developer tooling. It owns
process and protocol integration, retained workspace and session state, and
source-position projection. Ferret continues to own FQL parsing, compilation,
runtime semantics, VM execution, and core debugging behavior.

This document describes the implemented repository shape. User-visible status
and limitations are summarized in the root `README.md`; current source and tests
remain authoritative when implementation and documentation differ.

## System shape

```text
editor or language client
    -> ferretd lsp over stdio
    -> internal/lsp
    -> internal/language
        -> editor overlay or internal/workspace baseline
        -> Ferret analysis and formatting
        -> internal/source and internal/diagnostic projection

ferretd serve
    -> internal/daemon coordinates lifecycle
        -> internal/transport local listener
        -> internal/grpc
            -> internal/workspace
            -> internal/exec
            -> Universal Runtime API
                -> Ferret uapi -> native Ferret, or Wire -> hosted runtime

local daemon client
    -> client
    -> internal/transport dial
    -> local Unix socket or Windows named pipe
    -> internal/grpc services

debug adapter client
    -> ferretd dap over stdio
    -> internal/dap
    -> internal/workspace + internal/exec + internal/debug
    -> Universal Runtime API
        -> Ferret uapi -> native debugger, or Wire -> hosted debugger
```

The `lsp` and `dap` commands compose in-process services independently of
`ferretd serve`. The daemon exposes workspace and execution behavior over gRPC;
debugging is not currently a daemon gRPC capability. Daemon and DAP composition
each transfer a native Universal runtime from Ferret's `uapi.New` to an independent
`runtimes.Owner`. Compiled Sessions acquire and own bindings through child and
plan cleanup.

Daemon and DAP composition first build independent immutable runtime catalogs
from the same optional startup schema. Daemon Sessions and DAP launch select
exact names or the configured default,
acquiring Wire lazily during compiled Session creation. Initialization never
probes runtime reachability or debugger support.

## Dependency direction

Commands compose services and adapters. Protocol adapters translate requests,
responses, events, coordinates, and errors, then delegate to protocol-neutral
packages. Execution and debug domain packages consume the Universal Runtime API;
Ferret's upstream `uapi` package translates that contract to native runtime
objects.

```text
cmd/ferretd serve -> internal/daemon -> internal/transport + internal/grpc
                                       -> internal/workspace + internal/exec
cmd/ferretd lsp   -> internal/lsp -> internal/language -> internal/workspace
cmd/ferretd dap   -> internal/dap -> internal/workspace + internal/exec
                                    + internal/debug

domain services  -> internal/source + internal/diagnostic + internal/lifecycle
execution/debug -> github.com/MontFerret/api -> Ferret uapi -> Ferret
```

Protocol types do not flow into domain services. Mutable manager or session
internals do not flow into adapters. Cross-package ownership is represented by
explicit constructors, immutable values, copies, leases, and close hooks rather
than access to protected state.

## Package map

* `cmd/ferretd` owns Cobra commands, process context and signals, version output,
  stderr reporting, and top-level service composition.
* `internal/daemon` coordinates the local listener, gRPC health state, workspace
  and execution services, and graceful shutdown.
* `internal/transport` owns local endpoint parsing, defaults, listening, dialing,
  and platform security behavior.
* `internal/runtimes` owns startup definitions, strict file loading, endpoint
  normalization/validation, immutable metadata lookup, and runtime acquisition.
  Each `Owner` owns one shared native root, fresh Wire roots per acquisition,
  pending construction, and cleanup. A `Binding` supplies the resolved name,
  borrowed canonical runtime, and idempotent release. Discovery exposes only
  names, labels, providers, and the authoritative default name.
* `internal/grpc` translates the versioned daemon, workspace, and execution wire
  contracts without owning domain state.
* `client` is the supported public Go client. It hides generated clients and
  centralizes endpoint discovery, dialing, negotiation, conversion, streaming,
  and public error classification.
* `internal/workspace` owns process-local workspace identity, dynamic discovery,
  retained documents and Ferret syntax state, refresh, and close coordination.
* `internal/exec` borrows the composition-owned acquisition owner and owns compiled
  Sessions with their runtime bindings, common per-run execution state, `Parameters`, normalized
  `RuntimeOptions`, live output ownership, detached `api.Content` and
  `RuntimeFailure` results, one-shot Executions, watches, cancellation, lazy debug
  Plans, and debugger-runtime leases.
* Ferret's upstream `uapi` package adapts native runtime objects and diagnostics
  to the Universal API. Composition constructs an owning runtime with `uapi.New`;
  no local package translates between the two runtime APIs.
* `internal/debug` owns retained DebugSessions, commands, paused-state
  inspection, event streams, and cleanup.
* `internal/dap` adapts workspace, execution, and debug services to one stdio DAP
  session and owns stop-scoped DAP handles, client-coordinate conversion, and
  direct or virtual presentations for scope bindings and runtime pages.
* `internal/language` owns editor overlays, source snapshot resolution, analysis
  coalescing and caching, diagnostics, formatting, and language features.
* `internal/lsp` adapts the language service to LSP lifecycle, capabilities,
  request cancellation, notifications, and stdio framing.
* `internal/source` owns local file URIs and UTF-8-byte to UTF-16 position
  mapping. `internal/diagnostic` owns shared diagnostic projections.
* `internal/lifecycle` supplies focused synchronization primitives used by
  managers with matching close semantics.
* `proto/ferretd` contains versioned protobuf sources. `gen/` contains generated
  daemon, workspace, and execution Go code.

## State and resource hierarchy

Each daemon or DAP service graph transfers one shared Universal runtime from
`uapi.New` to its runtime owner, closed after child services and their Session
bindings. That runtime owns the native engine. Both compositions supply
`runtimes.NativeVersion`, checked against
the selected Ferret dependency in tests. An open workspace owns retained file
and document snapshots, but no execution engine.

Each graph also retains its own startup catalog. Supplying the same absolute
`--runtime-config` path aligns definitions without sharing services or connections.
Discovery is an in-memory metadata operation and makes no reachability or
capability claims. Internal Wire acquisition uses the owning `wire/client.New`
constructor and creates an independent logical connection and channel each time.
Each compiled Session acquires independently and retains its resolved name.
Daemon and DAP Wire defaults remain lazy. No Wire definition connects at startup.

Acquisition registers pending construction before I/O and publishes only while
the owner and caller permit it. Shutdown cancels and waits for construction and
rollback; release and shutdown share one retained close result per binding.
Neither connection establishment nor root closure holds the owner mutex. Binding
release requires callers to settle outputs, sessions/debuggers, and plans first:
Wire root closure gates new calls but does not forcibly close descendants.

An execution Session is a child of that workspace and owns an immutable
`api.Plan` compiled by its selected bound runtime. Each ordinary Execution is a one-shot
child of a Session and creates a fresh `api.Session`.

A Session can also lazily own one matching debug Plan. `internal/exec` builds an
execution runtime that owns one Universal debugger Session. A DebugRuntime
exposes that session's debugger capability and owns the debug-Plan lease through
the common runtime's one-time session close attempt. `internal/debug` layers
DebugSession identity, commands, presentation scopes, events, and state on that
DebugRuntime while consuming Universal debugger and source values directly.
Ferret's `uapi` forwards canonical debugger values and projects diagnostics.
Ordinary execution consumes its live output handle into detached content and
settles output and session cleanup before publishing its terminal state.
Debugger events already contain detached content. Snapshots and watcher events
copy content metadata and mutable bytes, never live handles.
Ordinary Executions and DebugSessions remain sibling resources
with distinct observable state machines. Closing a parent stops new runtime
creation, settles both child kinds, releases leases, and only then closes its
Plans and releases its binding. Parent closure cancels pending construction
before waiting for rollback. Composition cleanup then clears workspaces and
closes the owner, which closes the shared native root exactly once last.

The language service consumes workspace documents as saved-source baselines but
owns editor overlays separately. Opening or changing an editor document does
not mutate daemon workspace discovery or execution source.

## Implemented and future boundaries

Implemented protocol entry points are local gRPC for daemon/workspace/execution,
LSP over stdio, and single-session DAP over stdio. The debug protobuf source is
a placeholder and is intentionally excluded from generation. There is no debug
gRPC service or public debug client.

Workspace discovery loads the initial saved-source model synchronously, then a
workspace-owned watcher tracks eligible create, change, delete, and rename
operations until close. Session creation also reconciles its selected path so a
missed creation notification cannot prevent execution. Durable state and
eviction are not implemented.

The language service supports full-document editor overlays and document-local
language intelligence. Incremental synchronization, module resolution,
cross-file indexing, rename, code actions, workspace symbols, and dynamic
workspace-folder changes are not implemented.

These absences are boundaries, not extension points to fill during unrelated
work. Adding a capability requires changing its owning domain package first,
then the appropriate adapter and public documentation.

## Subsystem guides

* [Daemon and protocols](daemon.md)
* [Workspace model](workspace.md)
* [Language tooling](language.md)
* [Execution model](execution.md)
* [Debugging model](debugging.md)
* [Build and release](release.md)
