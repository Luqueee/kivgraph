---
title: Install
description: Install the published Kivgraph bundle, choose where it lands, and keep it up to date.
---

Kivgraph is distributed as a self-contained bundle. The installer detects the
platform, downloads the latest published release for it, verifies both the
release archive and the bundle checksums, and installs it without requiring Go,
Node.js or pnpm on the build side.

The release contains the Go server, the pinned LadybugDB library, the
TypeScript worker, the bundled Python AST worker, the pinned `rust-analyzer`,
the grammar manifest and the web viewer served by `kivgraph ui`.

## Published platforms

Linux `amd64`, macOS `arm64` and Windows `amd64`. Those are the three, and each
publishes exactly one architecture. On macOS only Apple Silicon is published;
`darwin/amd64` is out of scope by decision, and the installer says so when it
refuses rather than downloading something that will not run.

## Runtime requirements

- Bash on Linux and macOS; PowerShell `5.1` or later on Windows — the two
  installers are two programs, and the Windows one exists because `install.sh`
  cannot run where there is no POSIX shell
- Node.js `22` or later — the TypeScript worker is a Node process
- npm — only when installing a managed analyzer with `kivgraph toolchain`
- Python `3.10` or later when indexing Python — the bundled worker is a Python
  process
- The Dart or Flutter SDK when indexing Dart — the loader drives the Dart
  Analysis Server it supplies
- `scip-java` and the build tool of the repository (Maven, Gradle, sbt or mill)
  when indexing Java — Java is indexed by building it
- `scip-dotnet` and the .NET SDK when indexing C# — `scip-dotnet` runs
  `dotnet restore` and drives Roslyn
- `curl`, `tar` on Linux and macOS
- `sha256sum` or `shasum` on Linux and macOS

The bundle carries its own `rust-analyzer`. Indexing Rust repositories
additionally needs `cargo` on the `PATH`: the analyzer cannot load a Cargo
workspace without it.

The bundle does not carry `scip-java`, `scip-dotnet`, the Java build tools or
the .NET SDK, and the installer does not install them. `kivgraph doctor` reports
`toolchain.java` or `toolchain.csharp` as failing when a registered repository
declares the language and the configured indexer command (`java.indexer_command`,
`csharp.indexer_command`) cannot be found.

On Windows the installer also installs the Visual C++ redistributable, because
`kivgraph.exe` does not start without it — `STATUS_DLL_NOT_FOUND`, since the
LadybugDB DLL is MSVC-built. It is installed rather than carried in the bundle
so that Windows Update services it: a security fix that reaches every other
installation and not this one is not a trade a self-contained bundle wins.

## One command

On Linux and macOS, where the same line covers both because the installer reads
`uname` and picks its own archive:

```bash
curl -fsSL https://kivgraph.dev/install.sh | bash
```

On Windows:

```powershell
irm https://kivgraph.dev/install.ps1 | iex
```

That is the PowerShell shape of the line above it, and it gives up one thing in
the trade: `install.ps1` opens with `#Requires -Version 5.1`, which is a comment
rather than a guard when the text is piped into `Invoke-Expression` instead of
being run as a file. Every Windows version still receiving updates ships a newer
PowerShell than that, so what it costs is a clearer error on a machine that
would have failed anyway. Download it and run it as a file to keep the guard:

```powershell
$installer = "$env:TEMP\kivgraph-install.ps1"
irm https://kivgraph.dev/install.ps1 -OutFile $installer
& $installer
```

From a checkout, either installer runs directly:

```bash
./scripts/install.sh
```

To install a specific release instead of the latest one:

```bash
KIVGRAPH_VERSION=v0.10.4 ./scripts/install.sh
```

`KIVGRAPH_VERSION` is read by both installers, and so are
`KIVGRAPH_INSTALL_ROOT`, `KIVGRAPH_BIN_DIR` and `KIVGRAPH_RELEASE_BASE_URL`.

`KIVGRAPH_CONFIGURE` is read by both installers and accepts `ask` (the default),
`1` or `0`; see [configuring clients](#configuring-clients). `KIVGRAPH_GITHUB_TOKEN`
is read by `install.sh` only: it is an optional token sent as a bearer
`Authorization` header, for a private GitHub repository.

## Where it lands

On Linux and macOS the script installs the bundle in `~/.local/opt/kivgraph`
and puts launchers in `~/.local/bin`. On Windows it is
`%LOCALAPPDATA%\Programs\kivgraph` and `%LOCALAPPDATA%\Programs\kivgraph-bin`.
Override both with `KIVGRAPH_INSTALL_ROOT` and `KIVGRAPH_BIN_DIR`.

When the launcher directory is not on `PATH`, the installers ask for permission
before adding it persistently. On Linux and macOS, the installer prints a command
to activate it in the current shell: a child process cannot change its parent's
environment. On Windows, the `iex` form also updates the current PowerShell
session when you accept. Other running applications may need a restart.
Without an interactive terminal, or if you decline, the installer leaves
`PATH` unchanged and prints manual instructions. The PATH entry remains after
uninstall; remove it from your shell configuration or user environment if you
no longer want it.

It never modifies a registered repository or creates an index. Installing
Kivgraph and initialising it are two separate acts, with one exception that you
can decline: see below.

### Configuring clients

Once the bundle and its launchers are installed, the installer offers to run
`kivgraph configure`, which registers Kivgraph with your coding agents. That is
the only step that touches client configuration, and a failure there does not
roll back the installation. `KIVGRAPH_CONFIGURE` decides what happens:

| Value | Behaviour |
| --- | --- |
| `ask` | The default. On an interactive terminal it asks `[Y/n]` and runs `kivgraph configure` on an empty answer, `y` or `yes`. |
| `1` | Runs `kivgraph configure` without asking, when there is an interactive terminal. |
| `0` | Skips it and prints the command to run later. |

With no interactive terminal, the installer does not configure anything and
prints the `kivgraph configure` command to run later. `install.sh` reads the
answer from `/dev/tty`, so the piped `curl | bash` form can still ask. Any other
value is refused.

Once the launcher directory is on your `PATH`, verify both runtimes:

```bash
kivgraph version
kivgraph-ts-worker <<'EOF'
hello
EOF
```

## macOS and quarantine

The binaries are not notarized and the project uses no Developer ID. The
executable carries an ad-hoc signature, which is what Apple Silicon requires in
order to run at all.

Gatekeeper only blocks a file carrying the `com.apple.quarantine` attribute,
and neither `curl` nor `tar` writes it: a release downloaded with the installer
runs. A copy downloaded with a browser needs:

```bash
xattr -dr com.apple.quarantine ~/.local/opt/kivgraph
```

## Updating

```bash
kivgraph update --check
kivgraph update
```

Bundle replacement is atomic, preserves the configuration and graph state,
verifies the release and bundle checksums, and replaces the installed bundle.
The post-install runtime refresh may partially complete, fail, and make the
command exit non-zero. It also restarts an installed supervised daemon and
refreshes Kivgraph-managed user hooks, skills and MCP registrations. A stale
supervisor returns an error and is not restarted. Missing, foreign and
project-scoped
integrations are left alone. Client-owned `serve` and `ui` processes still
need a restart, or `--stop`, to use the new binary.

Development builds use a separate prerelease channel. Install one explicitly,
then select that channel for later checks:

```bash
release=vX.Y.Z-dev.N
curl -fsSL \
  "https://github.com/Luqueee/kivgraph/releases/download/$release/install.sh" |
  KIVGRAPH_VERSION="$release" bash
kivgraph update --channel dev
```

For a prerelease binary, omitting `--channel` already follows `dev`; stable
installations continue to follow the stable channel. `KIVGRAPH_UPDATE_CHANNEL`
can be used instead of the flag, including for the interactive update notice.

When `kivgraph` is invoked without a command from an interactive terminal, it
checks for a newer release with an 800 ms timeout and a 24-hour cache in the
platform cache directory (`$XDG_CACHE_HOME` on Linux, `$HOME/Library/Caches` on
macOS), under `kivgraph/update-check.json`. The check never blocks the command
when the network is unavailable.

Interactive command output uses semantic ANSI colours when the destination is a
terminal. Set `NO_COLOR`, or redirect the output, to keep it plain.

## Uninstalling

To remove the installed bundle and launchers without deleting configuration,
repository registrations or graph state:

```bash
uninstall_url=https://github.com/Luqueee/kivgraph/releases/latest/download/uninstall.sh
curl -fsSL "$uninstall_url" -o /tmp/kivgraph-uninstall.sh
bash /tmp/kivgraph-uninstall.sh
```

Use `bash /tmp/kivgraph-uninstall.sh --yes` for a non-interactive removal.
Windows users can run the corresponding `uninstall.ps1` with PowerShell. Both
scripts are release assets beside the installers.
