# Debugging Development

Debugging is split between the shared execution runtime, retained
protocol-neutral DebugSessions, and a single-session DAP adapter:

```text
internal/exec
    -> common execution runtime + lazy debug Plan + leased DebugRuntime
internal/debug
    -> retained debugger-specific Session state and lifecycle
internal/dap
    -> DAP requests, events, coordinates, and handles over stdio
```

The supported launch arguments and wire behavior are documented in
[the DAP guide](../dap.md).

## Debug runtimes and Plan ownership

An execution Session eagerly owns its normal Plan and lazily compiles one
matching debug Plan on its retained runtime binding, using the original source.
Lazy construction is coordinated so concurrent debug requests converge on one result. A failed debug compilation is retained
consistently with the Session's source snapshot.

`internal/exec` creates a DebugRuntime through the same lower-level machinery
as ordinary execution. The common execution state owns cloned parameters,
normalized `exec.RuntimeOptions`, immutable source/Plan data, manager-owned
cancellation, one Universal debugger Session, `RuntimeFailure`
materialization, and idempotent cleanup. Universal debugger events already
carry detached `*api.Content`; they are never consumed as live output handles.
The retained debug Session copies the complete metadata value and mutable
bytes when accepting completion and returning snapshots, preserving absent and
present-empty content, unknown lengths, and partial-content descriptors
through cleanup. The DebugRuntime exposes the Universal debugger capability
and owns the debug-Plan lease. It does not expose mutable Session maps, locks,
or child state.

## Retained DebugSessions

`internal/debug` requires an execution manager and registers its Session-child
cleanup hook during construction. Each DebugSession owns one `exec.DebugRuntime`
plus authoritative debugger lifecycle state, asynchronous command
coordination, event watchers, paused-state inspection, and terminal debugger
data. Breakpoints, frames, variables, values, references, stop reasons, and
source locations use `github.com/MontFerret/api/debugger` and `api/source`
directly. The package does not prepare runtime values, construct Universal
sessions, translate native debugger values, or release Plan leases
independently.

The concrete debug Session implementation is package-private; adapters consume
`debug.Manager` operations and immutable `SessionSnapshot` values.

Resolved breakpoint identities and reported hits use `debugger.BreakpointID`;
DAP owns the projection from those session-scoped identities to stable protocol
breakpoint IDs. Unknown binding modes are rejected by native Ferret.

Supported commands include start, continue, pause, step-in, step-over, step-out,
and terminate. Inspection includes threads, stack frames, scopes, variables, and
frame-scoped evaluation. Ferret decides executable locations, debugger stops,
stack semantics, values, and runtime behavior. Daemon lifecycle snapshots retain
canonical Universal debugger reasons, locations, and breakpoint identities while
adding daemon state, output/failure materialization, parameters, and options.
Locals and Parameters remain presentation scopes derived from the canonical
variable `Param` flag. Ferret's upstream `uapi` adapter bridges to native Ferret.
The debugger uses API-owned portable types directly; bytecode table identities
stay native and are converted when constructing frames and breakpoints. The
upstream adapter projects native diagnostics using each diagnostic's source and
preserves causes through standard Go error traversal. Pause and
inspection calls receive the request context; asynchronous execution commands
retain their manager-owned lifetime context.

Breakpoint replacement delegates one complete source set to Universal
`ReplaceBreakpoints` before execution, while stopped, and while running. DAP
constructs the ordered requests with next-executable-in-source binding; the debug
manager forwards their positions and options unchanged. Updates apply immediately
without automatically pausing execution. Ferret owns atomic publication,
unchanged IDs, unresolved bindings, and cancellation before publication. The
debug manager retains no duplicate breakpoint set and rejects replacement once
termination or close begins. A published success is not revoked by a later
cancellation or terminal transition.

Debug watches publish current and future ordered events through bounded buffers.
Lagging subscribers disconnect without blocking the session. Commands that run
execution invalidate paused-state inspection before externally visible running
events. Terminal states eventually close the common runtime and end every watch.

Closing a DebugSession is idempotent and guarantees eventual common-runtime
cleanup even when an individual caller stops waiting. Closing the parent
execution Session closes all DebugSessions and their DebugRuntimes before
releasing normal/debug Plans and the runtime binding. Pending debug compilation
and debugger construction are cancelled before Session close waits for creators.

## DAP composition

The `dap` command uses the same stdio handlers with either backend. Standalone
composition transfers its Universal runtime to its own runtime owner and owns
its workspace and launched Sessions. The daemon backend uses the public Go
client and borrows a workspace registration. Its launch acquires a dedicated
execution Session and DebugSession through the control stream. Both backends
acknowledge the resolved runtime name and supply the exact compiled source
bytes to the DAP coordinate index. Initialization acquires no runtime.

Launch explicitly selects its `program` through the same workspace refresh as
gRPC Session creation. A regular lowercase `.fql` file under `.tmp`, another
discovery-excluded directory, or a nested Go module is accepted without admitting
neighboring excluded files. Containment and nested-symlink restrictions remain.
Breakpoint paths, stack sources, and compiled snapshots keep the original source
identity; no copied source or substituted workspace is used.

Launch `cwd` remains the compilation/workspace root and the base for debugger
source identity. The optional Ferret-specific `workingDirectory` is passed
separately through `exec.RuntimeOptions` to debug Session creation. DAP rejects
explicit null, non-string, and blank values. The bound Session owns provider
policy: native overrides are absolute, canonicalized, locally validated, and may
be outside the workspace; Wire values retain exact bytes for host interpretation.
Omission retains no override, using the workspace root for native and the host's
default for Wire. Source paths remain local and unchanged.

Launch follows the DAP initialization and configuration sequence. The launch
request remains pending while breakpoints are configured. After
`configurationDone`, the adapter acknowledges configuration, starts the debug
Session, responds to launch, and then emits stopped or terminal events in the
required order.

Framed ingress runs independently from one serialized dispatch worker through a
64-request FIFO. Ingress validates controls before signalling pending-launch and
active-operation cancellation, without `eventMu` or protocol writes. Overflow
fails the adapter, cancels blocked work, and settles resources without requiring
another response. It never reconnects or replays a query.

A pending attempt exists from admission through the deferred launch-response
commit, including configuration. Queued launch tokens prevent lost cancellation
before dispatch. Matching `cancel` fails the original launch exactly once with
`message: "cancelled"`, with cleanup causes retained separately in error details.
Missing/unknown/completed IDs are successful no-ops. Valid termination and
disconnect mark the current and every already queued launch under the state lock,
then interrupt active work outside it. Termination retains that snapshot until
dispatch to validate whether any affected attempt was admitted. Restart/suspend
modes are rejected before any effect. Configuration-time start cancellation
retains its error for reconciliation or the queued control, preserving control
acknowledgments and launch-failure/event ordering.
Unpublished attempts roll back and permit another launch. Once published, abort
ends the one-launch session. Temporary request contexts never own the published
debugger's execution lifetime. Outcome commitment and cancellation share the
state lock; writes and all blocking teardown waits happen outside that lock.

DAP temporarily retains the resolved breakpoint bindings configured before
start. Once start is accepted, those bindings are frozen under the adapter's
event lock and used only to interpret the initial native entry suspension.
An exact source/line/byte-column match produces one breakpoint stop with the
existing DAP IDs, taking priority over `stopOnEntry`. The adapter discards the
bindings after the initial stop or terminal/watch cleanup. Live replacements
continue immediately and cannot retroactively change the initial stop.

`internal/dap` owns client path format, byte/UTF-16 source-coordinate and base
conversion, message sequence numbers, and all integer frame, scope, and variable
handles. The execution Session snapshot exposes its immutable compiled `Text`;
DAP retains one `sourceCoordinates` index from those exact bytes alongside the
owned launch. Index construction records native LF line boundaries and paired
byte/UTF-16 decoder boundaries, including one-byte replacement decoding for
malformed UTF-8. Requests and responses use exact boundaries without clamping or
reading current workspace/disk contents. CRLF terminators are excluded from
logical columns while original byte offsets remain intact. The LSP mapper has
different clamping and line semantics and is not used here.

Breakpoint decoding preserves omitted columns separately from explicit zero;
response serialization preserves real zero coordinates. Bound breakpoints use
resolved native locations, unbound breakpoints use requested locations, and
stack frames use the same converter. Native coordinates pass through
`internal/debug` and the Universal API unchanged. The
adapter consumes Universal debugger frames, variables, values, source locations,
and value references directly. It derives frame indexes from Universal frame
ordering and projects session-scoped breakpoint and value references into DAP
integer handles.

Inspection uses the debug Session's existing lifecycle event sequence to identify
a stop. Frame indexes, (frame, scope kind) pairs, runtime references, and
absolute binding ranges have reverse DAP handle lookups. The first scopes request
detaches the frame's bindings. Later scope requests and range expansions reuse
that snapshot. Range nodes share its storage and are allocated only when their
parent is listed. Scope counts refer to the immediate view, including range
nodes. Runtime reads use the canonical UAPI `VariablePage`
through the debug manager and its stopped-session command lock. Each runtime
handle fixes its immediate presentation when issued. Ranges and continuations
retain a reference, kind and signed 64-bit source interval. They share only
partition arithmetic with the detached scope view. Core owns safe access and
stop-scoped reference identity. Wire revision v2 carries the same requests,
presence-aware counts and portable inspection errors.

For non-paging clients, a runtime reference with two potentially present child
kinds gets separate Named and Indexed groups at handle creation. Counts alone
cannot establish readability. Listing the groups uses only retained metadata,
and each group reads its own source kind on expansion. For an unknown-size
view, requesting only the continuation slot reads one row at the end of the
current window. A missing row establishes exhaustion. A read or validation
error fails the request through the ordinary inspection path and discards
the batch. The runtime has no separate existence check for that row.

Framed ingress tracks queued variables requests by sequence within the bounded FIFO. Dispatch atomically transfers each request to active ownership and fails a cancelled queued page before inspecting the runtime. Ingress can interrupt an active page by the same sequence. The adapter
orders cancellation against publication under the state lock and interrupts
the operation outside that lock. If a host already issued UAPI references, a
retry during that stop reuses them. The adapter only discards its own private
batch. A targeted page cancellation keeps the session stopped.

A response stages only new mappings. Runtime reads take place outside the
adapter event and handle locks. Inspection successes and failures share the
same encoded JSON limit. At the ordered write, the adapter checks cancellation,
ownership, recorded watch failure and the authoritative stopped sequence before
publishing the batch. The remote backend checks the stop over gRPC before
taking the publication locks and then checks the newest received lifecycle
sequence during commit. The stop check observes the retained Wire connection
outcome even when the connection observer has yet to run. A failed read,
conversion or publication leaves all prior mappings usable within their stop.
A write failure after publication follows normal transport shutdown. Running
watch events older than the mapped stop cannot invalidate its handles.

Current handle payloads are invalidated whenever execution runs, steps,
completes, fails, terminates, or the adapter cleans up. The allocator remains
monotonic for the adapter session and never recycles an integer, so a stale
paused-state reference cannot alias a later frame or value. Typed tombstones for
the most recently invalidated non-empty handle set let the adapter distinguish
recognized late IDE inspection from malformed, wrong-kind, or random handles.
Late scopes and variables receive empty successful responses; passive hover and
watch evaluation does the same, while active or unfamiliar evaluation contexts
remain errors.

The adapter retains one canonical filesystem identity for the launched source
alongside its user-facing path. Replacement, DAP ID publication, and response
emission remain ordered with debugger events. Requests are dispatched sequentially,
so the final successful replacement determines the active set. Stable DAP IDs use
the requested source and position, independently of resolved locations. Removed
native-to-DAP mappings remain available until all outstanding execution commands
have had their stop events processed, preserving already-decided hits. They are
then discarded; terminal events and watch completion release remaining native
mappings. Requested-location identities last for the adapter session so removing
and re-adding a breakpoint preserves its DAP identity. Breakpoint paths are resolved
against the launch root and compared by canonical path or operating-system file
identity, while debugger calls continue using the launched spelling. VS Code configures stored
breakpoints from other workspace files during startup; the adapter reports those
and unavailable local sources as unverified without transferring ownership or
mutating debugger state.

Serialized writes preserve DAP message framing and sequence order. Stdout
contains DAP messages only. The command injects the same stderr-backed JSON
logger and `--log-level` contract used by `serve`; ordinary lifecycle and
failure diagnostics use the default `info` verbosity, while `debug` adds
semantic DAP request, response, and event records. Each diagnostic is one JSON
object followed by a newline.

Request handlers select safe logging fields explicitly, and the common response
path records failures before writing their unchanged DAP error responses. After
launch, the logger carries the existing workspace, execution Session, and
DebugSession IDs. Trace records include compact identifiers, paths, counts, and
handle values but never serialize arbitrary protocol objects, query contents,
parameters, expressions, evaluated values, or output contents. DAP `output`
events remain protocol messages on stdout even when their category is `stderr`;
process diagnostics always go directly to stderr. Fatal adapter errors are
returned to the command for process-facing reporting rather than logged and
returned at both layers.

## Runtime results and cleanup

Runtime errors stop as inspectable DAP exceptions. Continuing from that stop
reports error output and terminal events. Successful completion reports encoded
result output and successful exit. If a command returns completion output together
with an error, the debug Session retains both and DAP emits the available result
before the failure output and unsuccessful exit. DAP reads the detached
`Content.Data`; successful and failed exits preserve output, exited, then
terminated event ordering. Retained content remains valid after debugger
cleanup and is isolated between observers. Explicit termination ends the
session without inventing a normal process exit.

At the first suspension on a Wire runtime, the debug Session observes the
logical connection used by its compiled parent. Unexpected loss while stopped
publishes a retained failure with the runtime name and transport cause. During
a resume the command owns its terminal result and any partial output. A
subsequent stop checks for loss before publication. The terminal transition
detaches the observer.

Standalone adapter cleanup interrupts active work, waits for preparation rollback, cancels
and joins the watch outside `eventMu`, terminates and closes the DebugSession,
closes its execution Session, closes the workspace, closes each manager, and
then closes the runtime owner exactly once. The execution Session releases its
binding after children, leases, and plans settle.
Owners close the shared native root and any remaining Wire roots after child
cleanup; binding release never substitutes for output/session/debugger/plan
settlement. The common execution state
owns the Universal debugger Session and performs cancellation and its one-time
close attempt. The DebugRuntime releases its debug-Plan lease afterward even
when cleanup reports failure. Repeated disconnect, termination, context
cancellation, or transport failure cannot release resources twice. Termination
also closes the compiled Session and releases its binding; it never stops the
external application or Wire server. Preparation rollback failures remain in
failure details and final close results. Watch/send failure settles outstanding
launch state and cannot emit duplicate terminal events.

Daemon-connected cleanup cancels and joins the local watch and releases the
controlling stream. The daemon settles that stream's execution Session through
the existing execution close hook. Workspace closure and daemon shutdown also
settle those children. Per-operation cancellation is separate from stream
closure. Wire can finish a bounded allocation after cancellation to recover and
release its remote handle.

## Deliberate exclusions

DAP uses one controller per launched query. Starting a debugger requires a
saved workspace source. Attaching to existing execution, restarting sessions,
mutating variables, reverse execution, and advanced breakpoint forms remain
outside the supported contract.

## Testing changes

Execution-runtime tests own lazy debug Plan behavior, lease lifetime, shared
parameter/options semantics, setup rollback, cancellation, output/failure
conversion, and Universal-session cleanup. Dependency integration tests exercise
the upstream adapter, live breakpoint publication, and diagnostic identity.
Debug-manager tests use Universal debugger Session fakes and own commands, state
transitions, event ordering, watcher lag, paused-state inspection, terminal
retention, parent cleanup, and concurrent close. DAP tests own initialization
defaults, launch sequencing, coordinate conversion, breakpoints,
request/response/event ordering, handle invalidation, output and termination
behavior, framing, and cleanup. The DAP live-breakpoint test composition fixture
registers one channel-controlled native host function to gate actual execution;
all adapter operations still use the Universal API. Native imports for this
fixture are confined to runtime construction and host-function registration.
Runtime inspection tests also register native collections and debugger-safe
providers to measure child reads and exercise the same values on a Wire host.
The process test constructs the external host through UAPI.

Concurrency tests should use deterministic debugger hooks or events rather than
sleeps. Performance-sensitive changes should examine debug Session creation,
command dispatch, event fan-out, variable materialization, handle retention,
goroutine lifetime, and contention without merging execution and debug ownership
into a generic model.
