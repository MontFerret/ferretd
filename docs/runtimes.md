# Runtime configuration

`ferretd` uses its built-in Ferret runtime by default. To run or debug a query
with the custom functions registered by your application, configure a target
for the application's [Ferret Wire server](https://github.com/MontFerret/wire).
The target must support Wire handshake revision `v2` (Wire `v1.0.0-alpha.6`).

## Configure a runtime

Save a file such as `runtimes.json`:

```json
{
  "defaultRuntime": "local",
  "runtimes": [
    {
      "name": "application",
      "label": "My application",
      "provider": "wire",
      "endpoint": "tcp://127.0.0.1:9000",
      "insecure": true,
      "connectTimeout": "5s"
    }
  ]
}
```

The example opts into plaintext for a local development server. Omit
`insecure` or set it to `false` to use TLS with system trust and server
identity verification. TLS failures do not trigger a plaintext retry.

Pass the file to the daemon or configure your editor to pass it to the debug
adapter:

```sh
ferretd serve --runtime-config /absolute/path/runtimes.json
ferretd dap --runtime-config /absolute/path/runtimes.json
```

| Field | Meaning |
| --- | --- |
| `defaultRuntime` | Name selected when a run or debug launch leaves the runtime unspecified. Defaults to `local`. |
| `name` | Unique, case-sensitive name. It must be nonempty and have no surrounding whitespace. `local` is reserved for the built-in runtime. |
| `label` | Display name. Defaults to `name` when omitted or empty. |
| `provider` | Use `wire` for configured targets. The implicit `local` target is labeled `Built-in Ferret` and uses provider `native`. |
| `endpoint` | `tcp://host:port` with a hostname or IP address and a port in `1..65535`. Use brackets around IPv6 addresses. |
| `insecure` | Boolean. Set to `true` only for a plaintext server. Defaults to `false`. |
| `connectTimeout` | Positive duration string, such as `"5s"`. Defaults to `5s`. |

The file is read once at startup. Relative paths are resolved from the
process's working directory. An explicit missing or invalid file fails
startup. The loader rejects unknown fields, null typed fields, wrong types,
trailing JSON values, and explicitly blank or unknown defaults. Endpoints
cannot contain user information, paths, queries, or fragments.

The daemon and standalone adapter each read their own configuration and
connect only when a session selects a Wire runtime. Daemon-connected DAP uses
the daemon's existing catalog and acquires its runtime there. The outbound Wire settings are
independent of the daemon's own [listening endpoint and authentication](daemon.md).

## Choose a runtime for a run or debug session

- **Go client.** Set `CreateSessionRequest.RuntimeName` to `"application"` to
  select the configured target. Leave it empty to use the daemon's default.
  `CreateSession` and `GetSession` report the resolved runtime in
  `Session.RuntimeName` on API 1.3 and later. For debugging over API 1.5 use
  `AcquireDebugRequest.RuntimeName` and read `DebugSession.Info().RuntimeName`.
- **Debug adapter.** Set `"runtimeName": "application"` in the launch
  configuration. Pass the runtime file when starting standalone DAP or to
  `serve` for daemon-connected DAP. See
  [DAP launch arguments](dap.md#launch) and
  [runtime selection compatibility](dap.md#runtime-selection-compatibility).

`Client.ListRuntimes(ctx)` returns the default name and a name-sorted list of
targets with their names, labels, and providers. It reports configured targets
without connecting to them. On older compatible daemons that lack discovery,
the Go client returns an error matching `client.ErrUnsupportedOperation`.

A session keeps its selected runtime for every execution and any lazy debug
compilation. If the connection is lost, create a new session to reconnect.
Unavailable targets fail session creation without fallback. Runtime lookup
and acquisition failures can be identified with `client.ErrRuntimeNotFound`
and `client.ErrRuntimeUnavailable`. See
[daemon API compatibility](development/daemon.md#grpc-services-and-compatibility)
for version negotiation and selector acknowledgment.

## Working directory

The query source is loaded from the daemon or adapter's local workspace. A
working directory override only changes where runtime filesystem operations
are resolved:

| Runtime | Default | Override |
| --- | --- | --- |
| Built-in Ferret | The workspace root | An existing absolute local directory, which may be outside the workspace. |
| Wire | The application's runtime default | A path passed verbatim to the application for interpretation and validation. |

Use `ExecutionOptions.WorkingDirectory` in the Go client or
`workingDirectory` in a DAP launch. Source names and paths do not copy files
to the application or remap its filesystem.
