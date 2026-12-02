# ferretd

`ferretd` powers [Ferret](https://github.com/MontFerret/ferret) editor integrations.
Edit `.fql` files with diagnostics, completion, and formatting, then run queries
or debug them with breakpoints and variable inspection.

## Use it in your editor

Install the Ferret extension for [VS Code](https://marketplace.visualstudio.com/items?itemName=ferretlang.ferret-lang)
or the plugin for [JetBrains IDEs](https://github.com/MontFerret/editorium/tree/main/extensions/jetbrains),
then open a `.fql` file. Both integrations bundle `ferretd` for supported
platforms and start it as needed.

## Use it standalone

Download the archive for your platform from [GitHub Releases](https://github.com/MontFerret/ferretd/releases),
extract it, and put `ferretd` (`ferretd.exe` on Windows) on your `PATH`.
Alpha builds are available for macOS, Linux, and Windows on x86-64 and ARM64.

```sh
ferretd --version
ferretd --help
```

| Command | What it starts |
| --- | --- |
| `ferretd serve` | A local daemon for running queries through the [Go client or gRPC](docs/daemon.md). |
| `ferretd lsp` | A [language server](docs/lsp.md) for editor integrations. |
| `ferretd dap` | A [debug adapter](docs/dap.md) for editor integrations. |

## Documentation

- [Run and debug queries with your application's Ferret runtime](docs/runtimes.md)
- [Build from source, run checks, and package releases](docs/development/release.md)
- [Contributor verification and review](docs/development/engineering.md#verification)
- [Architecture and subsystem guides](docs/development/architecture.md)
