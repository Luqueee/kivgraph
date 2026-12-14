# Kivgraph

[![kivgraph MCP server](https://glama.ai/mcp/servers/Luqueee/kivgraph/badges/score.svg)](https://glama.ai/mcp/servers/Luqueee/kivgraph)

**Give your coding agent a map of your code.** Kivgraph builds a local semantic
code graph across your repositories and makes it available through the Model
Context Protocol (MCP). Find callers, follow dependencies and understand the
impact of a change without navigating by text search alone.

[Documentation](https://kivgraph.dev/) · [Quickstart](#quickstart) ·
[Languages](#languages-and-platforms) · [Benchmarks](#benchmarks) ·
[License](LICENSE)

[![Kivgraph graph viewer preview](docs/assets/kivgraph-viewer.png)](docs/assets/kivgraph-ui-demo.mp4)

[Watch the graph viewer demo](docs/assets/kivgraph-ui-demo.mp4) ·
Run `kivgraph ui` to explore a published graph in 3D.

## What you can do

- **Understand a symbol:** find its definition, references and implementations.
- **Trace a change:** explore its dependencies, consumers and blast radius.
- **Navigate across repositories:** discover relationships between registered
  projects, not just files in the current checkout.
- **Work with your agent:** connect Claude Code, Claude Desktop, Codex,
  OpenCode or Oh My Pi through MCP.
- **Explore locally:** query an immutable published graph or browse it in the
  read-only viewer.

Go, TypeScript and Rust relationships use `go/types`, the TypeScript checker
and `rust-analyzer`, rather than name matching. Coverage and resolution vary by
language and configuration; reported unresolved references are not presented as
exact matches. Kivgraph focuses on code relationships, not automatic discovery
of every runtime flow between services.

## Quickstart

### 1. Install

Linux and macOS:

```bash
curl -fsSL https://kivgraph.dev/install.sh | bash
```

Windows (PowerShell 5.1 or later):

```powershell
irm https://kivgraph.dev/install.ps1 | iex
```

The installers verify the release archive and bundle checksums and ask before
adding the launcher directory to your `PATH`. On Linux and macOS, follow the
printed instructions to activate it in your current shell. You can also copy the
command for your platform from [kivgraph.dev](https://kivgraph.dev/#install).
For requirements and installation options, see the
[installation guide](landing/src/content/docs/install.md).

### 2. Index and connect

Register a repository and publish its graph. Adjust the path and languages for
your project:

```bash
kivgraph init --repository project=/absolute/path/to/project --languages go,typescript,rust
kivgraph doctor
kivgraph index --full
kivgraph configure
```

Repeat `--repository` to register multiple projects. `configure` connects
supported coding agents; it does not index repositories. See the
[quickstart guide](landing/src/content/docs/quickstart.md) for client setup and
[installation guide](landing/src/content/docs/install.md) for prerequisites.

For a project-local index instead, run `kivgraph index` from the project
directory. View that graph with `kivgraph ui --config .kivgraph/config.yaml`.

## MCP tools

| Question | Tool |
| --- | --- |
| Who calls or references this? | `find_references` |
| Who implements this type or method? | `find_implementations` |
| What might break if I change it? | `get_blast_radius` |
| What does this depend on? | `trace_dependencies` |
| Who uses it from another repository? | `find_cross_repo_consumers` |
| Where is it declared? | `find_symbol` |
| Which files match an intent? | `find_by_intent` |
| What is declared in this file? | `get_file_outline` |
| What is the source of these symbols? | `get_source` |
| What is known about this symbol? | `get_symbol` |
| What is indexed, and is it current? | `list_repositories`, `graph_status` |
| How is indexing progressing? | `get_index_status` |

Graph-query tools require a published generation. The two consent-gated indexing
tools require a configured indexer. See the
[MCP reference](docs/protocol/mcp-surface-v3.md) for the full contract.

## Languages and platforms

| Language | Semantic support | Analyzer |
| --- | --- | --- |
| Go | Exact where resolved | `go/types` |
| TypeScript | Exact where resolved | TypeScript checker |
| Rust | Exact where resolved | `rust-analyzer` |
| Python | Exact with analyzer; candidates in fallback | Pyright/BasedPyright or bundled AST worker |
| Dart | Exact where resolved | Dart Analysis Server |
| Java | Exact where resolved | `scip-java` |
| C# | Exact where resolved | `scip-dotnet` |
| Mojo | Candidates; coverage is a lower bound | Mojo SDK language server |

`EXACT` requires sufficient evidence; `CANDIDATE` is a plausible but unproven
relationship. Coverage varies by language, project and configuration, and
analyzers or toolchains may need to be installed separately.

Published bundles target Linux amd64, macOS arm64 and Windows amd64. Indexing
requires an OS-enforced memory budget; it is supported on Linux and Windows when
the limit can be enforced. On macOS, Kivgraph can serve an existing graph but
cannot build a new one under this policy. Node.js 22 or later is required; see
the [installation guide](landing/src/content/docs/install.md) for the full
requirements.

## Benchmarks

Kivgraph can reduce token use for some individual code-navigation queries,
particularly across repositories. Results vary: the
[end-to-end agent benchmark](benchmarks/agent-e2e/report.md) did not demonstrate
reliable net token savings over long conversations. See [benchmarks](benchmarks/)
for results and methodology.

## Development

```bash
make build
make test
make semantic-coverage
make test-ladybug
```

`make test-ladybug` configures the pinned native library for the LadybugDB test
suite. See [AGENTS.md](AGENTS.md) for development and verification conventions,
and [docs](docs/) for architecture and technical documentation.

## License

Kivgraph is distributed under the [Apache License 2.0](LICENSE). Dependency
notices are in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
