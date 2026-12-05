# Local daemon and Go client

`ferretd serve` opens a local gRPC endpoint for tools that manage workspaces and
run Ferret queries. It runs until interrupted or until a client requests shutdown.
For editor diagnostics or debugging, use the [language server](lsp.md) or
[debug adapter](dap.md).

## Start the daemon

```sh
ferretd serve
```

The Go client discovers the same default endpoint as the daemon. On macOS and
Linux, the daemon uses `$XDG_RUNTIME_DIR/ferret/ferretd.sock`, falling back to the
user cache directory. On Windows, it uses `\\.\pipe\ferretd`. These native
transports use OS permissions and do not require a bearer token.

To choose a native endpoint, pass `--endpoint unix:///absolute/path` or
`--endpoint npipe:////./pipe/name`. For example:

```sh
ferretd serve --endpoint unix:///tmp/ferretd.sock
```

The daemon writes newline-delimited JSON diagnostics to stderr. Use
`--log-level debug` for additional detail. The accepted levels are `debug`,
`info` (default), `warn`, and `error`.

## Connect over loopback TCP

Integrations that need TCP can ask the daemon to bind to a port assigned by the
OS. Supply a nonempty bearer token through the environment:

```sh
export FERRETD_AUTH_TOKEN="$(openssl rand -base64 32)"
ferretd serve --endpoint tcp://127.0.0.1:0 --auth-token-env FERRETD_AUTH_TOKEN
```

Read the actual endpoint from the `ferretd.ready` JSON event on stderr:

```json
{"event":"ferretd.ready","endpoint":"tcp://127.0.0.1:49152","version":"...","message":"ferretd started"}
```

Use the reported nonzero port and send the bearer token with every RPC,
including health checks and streams. The readiness event appears at every log
level and omits the token. The only supported TCP listener address is
`tcp://127.0.0.1:0`, which uses authenticated IPv4 loopback without TLS.
See the [transport contract](development/daemon.md#local-transport) for details.

In the Go client, parse the endpoint with `client.ParseEndpoint(reportedEndpoint)`
and dial with both `client.WithEndpoint(endpoint)` and
`client.WithBearerToken(token)`. With an explicit native endpoint, use only
`client.WithEndpoint(endpoint)`.

## Run a query from Go

The supported Go client is `github.com/MontFerret/ferretd/client`. It negotiates
API compatibility when connecting. The following function opens a workspace at
an absolute `projectRoot`, compiles its saved `main.fql`, starts one execution,
and returns the terminal snapshot. Its caller can inspect `Output` or `Failure`
on that snapshot.

```go
package example

import (
	"context"
	"time"

	"github.com/MontFerret/ferretd/client"
)

func runQuery(ctx context.Context, projectRoot string) (client.Execution, error) {
	c, err := client.Dial(ctx)
	if err != nil {
		return client.Execution{}, err
	}
	defer c.Close()

	workspace, err := c.Workspaces().Open(ctx, projectRoot)
	if err != nil {
		return client.Execution{}, err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = c.Workspaces().Close(cleanupCtx, workspace.ID)
	}()

	executions := c.Executions()
	session, err := executions.CreateSession(ctx, client.CreateSessionRequest{
		WorkspaceID:  workspace.ID,
		RelativePath: "main.fql",
	})
	if err != nil {
		return client.Execution{}, err
	}

	execution, err := executions.CreateExecution(ctx, client.CreateExecutionRequest{
		SessionID: session.ID,
	})
	if err != nil {
		return client.Execution{}, err
	}

	watcher, err := executions.WatchExecution(ctx, execution.ID)
	if err != nil {
		return client.Execution{}, err
	}
	if _, err := executions.RunExecution(ctx, execution.ID); err != nil {
		return client.Execution{}, err
	}

	for {
		event, err := watcher.Recv()
		if err != nil {
			return client.Execution{}, err
		}
		if event.Execution.State.Terminal() {
			return event.Execution, nil
		}
	}
}
```

The example assumes it owns the workspace. Reopening the same root returns the
same workspace ID, and closing the workspace closes its sessions and executions.
A client disconnect leaves those resources open. For a shared workspace, close
only the sessions and executions your integration owns.

A session uses the saved source from the time it was created. Create a new
session to pick up edits, or create another execution from the same session to
rerun the compiled query with different `Parameters`. You can use
`GetExecution` to retrieve terminal output or failure later, or
`CancelExecution` to stop an active run. To set the runtime filesystem root,
use [`ExecutionOptions.WorkingDirectory`](runtimes.md#working-directory).

For runtime discovery and selection, see [Runtime configuration](runtimes.md).
For API 1.4 recovery when a session creation reply is lost, see
[Recoverable session acquisition](development/execution.md#recoverable-session-acquisition-api-14).
For workspace tracking and source rules, see [Workspace development](development/workspace.md).

## Debug a query from Go

Use `Client.Debug().Acquire` with a registered workspace ID and a relative
source path. The daemon refreshes that saved source and compiles it using the
selected runtime. An empty runtime name selects the daemon default.

```go
session, err := c.Debug().Acquire(ctx, client.AcquireDebugRequest{
    WorkspaceID: workspace.ID,
    RelativePath: "queries/main.fql",
    RuntimeName: "application",
})
if err != nil {
    return err
}
defer func() { _ = session.Close(context.Background()) }()

info := session.Info()
fmt.Println(info.RuntimeName, info.Source.Revision)

if err := session.Start(ctx); err != nil {
    return err
}
for event := range session.Events() {
    if event.State == client.DebugStopped {
        frames, err := session.Frames(ctx, event.Sequence)
        if err != nil {
            return err
        }
        fmt.Println(frames)
        if err := session.Continue(ctx); err != nil {
            return err
        }
    }
}
return session.Err()
```

`Info` includes the original source identity and a copy of the compiled bytes.
A stopped event's sequence identifies the stop for frame, scope, variable,
and evaluation calls. Read events continuously because the session uses a
bounded queue. A command context can cancel one operation. `Close`, connection
loss, workspace closure, and daemon shutdown end the debugger lifetime. The
daemon settles both debugger and execution resources at the end of the stream
and keeps the registration available to other clients until its owner closes it.

API 1.5 adds this capability to the 1.x family. Older 1.x versions still
support their existing operations. Debug acquisition on an older daemon returns
`client.ErrUnsupportedOperation` before acquiring a Session. The same local
endpoint and authentication rules apply to debugger operations.

The debugging stream limits requests to 4 MiB, responses and events to 8 MiB,
and compiled source snapshots to 4 MiB. Oversize messages fail explicitly.
A failed inspection can be retried explicitly at the same stop. A lost
debugger must be acquired again.
