# ADR 0166: Resolve Mojo uses from the consuming document

Mojo uses the installed SDK's `mojo-lsp-server`, not a Python AST or a name
index. On SDK `1.2.0`, asking either of two overloads for its references
returned no locations even while the importing file was open. Asking for the
definition at the call through an import alias returned the `Int` overload;
changing the argument to `String` in a fresh session returned the other one.
An empty reverse lookup is not evidence that a Mojo declaration has no users.

The loader uses one immutable version of each document per pass. It enumerates
document symbols and semantic tokens, resolves uses at their source positions,
and emits the shared semantic payload. Resolved targets among indexed
declarations are published as `CANDIDATE`, not exact: the server does not
signal when diagnostics are complete, so a later diagnostic may invalidate a
resolution. The graph records a repository-level completeness limitation.
External definitions do not become edges by name. An unavailable analyzer
leaves a declared repository-level hole instead of stopping other languages.

SDK `1.2.0` uses byte columns for these operations: following an emoji, a
call at UTF-8 column 18 was not found at UTF-16 column 16. The integration
fixture must exercise actual SDK positions, not just ASCII or a mock server.

The original probes used a two-file importer with overloaded declarations.
Their script was not retained, so the reverse-lookup and UTF-16 negative
observations cannot be replayed from this repository. The positive definitions
and UTF-8 positions are exercised with `testdata/mojo/basic` by
`go test ./internal/mojoloader -run '^TestMojoSemanticCoverage$'`.

A Mojo declaration is scoped to its repository-relative module file. The
signature distinguishes overloads without putting a line number in persistent
identity. `MOJO_LSP_DEF` and `MOJO_LSP_USE` are new provenance codes; existing
codes and keys do not change. Existing generations acquire Mojo facts through
a full rebuild. There is no new query tool or native database schema.
