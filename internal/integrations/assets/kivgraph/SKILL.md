---
name: kivgraph
description: Use Kivgraph's local MCP server to search symbols, read their source, and follow references, dependencies, cross-repository consumers and graph status in the indexed code graph.
license: Apache-2.0
compatibility: Requires the Kivgraph MCP server registered as `kivgraph`.
---

# Kivgraph

Use the `kivgraph` MCP server when the task needs evidence from the indexed
Go, TypeScript, Rust, Python, Dart, Java, C# or Mojo repositories rather than a
text-only search.

## Visible tool use

Before every Kivgraph MCP call, send a brief user-visible preamble in the
conversation's language: Kivgraph · <tool> — <target>: <purpose>. Name the
exact tool, queried symbol/file/repository/scope, and question it answers. For
parallel calls, one preamble may list each call; announce repeats too. State
intent, not success; do not dump other arguments or secrets. For
`find_by_intent`, quote its exact "intent" value as the target, never a summary.
This notice
is not approval for `index_project` or `start_index_project`. Freshness is a
gate: if `graph_status` does not attest the target checkout and generation, use
consent-gated `start_index_project`, poll `get_index_status` to completion,
reconnect if `graph_status` was absent, then call `graph_status` again before
using graph evidence. Only the default profile carries content freshness.

For example: `Kivgraph · find_references — NewServer: check who calls it.`
For `find_by_intent`: `Kivgraph · find_by_intent — "HTTP endpoints and routes": find the declarations that implement it.`

## Workflow

Start with the question, not with a survey of the corpus. Two of these tools
describe the whole install and cost accordingly; the rest answer about one
symbol. Measured over MCP on a 53-repository index, counted in `cl100k_base`:

| the call | tokens |
| --- | ---: |
| `graph_status` | `5541` |
| `list_repositories` | `4787` |
| `find_references`, one symbol | `1618` |
| `find_symbol`, one exact name | `1539` |
| `get_source`, one declaration | `788` |
| `find_by_intent`, `view: "files"` | `300` |
| `get_symbol`, one declaration | `245` |

The first two scale with the corpus and say nothing about your symbol. Opening
every session with both spends `10328` tokens before the first question is
asked, which is 34 times what that question costs. Reach for them when you
need what they hold, which is not usually.

An installation can expose several independent profiles through the same
server. Query tools accept `profile` as a list and use the configured default
when it is omitted. Every query accepts several names or `["*"]` alone;
`graph_status` and `list_repositories` enumerate all profiles when the argument
is omitted. Their multi-profile responses carry `profiles` and
`cross_profile_edges: "not_resolved"`; rows identify the profiles that supplied
them, identical rows are deduplicated, and completeness is the weakest selected
profile. Never combine `"*"` with another name. When several profiles exist, a
stable-key selector must name exactly one profile; the addressable
repository/path/qualified-name triple remains portable across profiles.

1. **When you do not know the name, start with `find_by_intent`.** It takes a
   plain-language description and answers with the ranked symbols and, under
   `view: "files"`, just the files to open -- `300` tokens against `558` for
   the same query without it. Two things decide whether it answers at all, and
   both are yours. **Pass `keywords` with the identifier words you would guess
   this code uses**, even when you are guessing: the index reads identifiers,
   and your phrase is the one thing it cannot expand -- `picture` will not
   reach `image` and `crash` will not reach `panic`, but you can say both. And
   **name `repo` when you know which project it is**: one page of rows is
   shared by every indexed repository, and the largest one fills it whether or
   not it is right. Its rows match text rather than edges -- `match: lexical`,
   or `lexical+calls` for a row credited for the terms its resolved calls reach
   -- so confirm one with `find_references` before acting on it, and prefer
   grep when you already know the name.
2. **When you do know the name, ask the question directly.** Do not resolve
   the symbol first. `find_references` takes `name` on its own: with one
   declaration of that name it answers about it, and with several it names the
   candidates as `repository:path:line`, so the usual question costs one call
   and not two. The same holds for `get_blast_radius` and
   `trace_dependencies`. `find_symbol` is for the case where locating the
   declaration *is* the question -- by name, qualified name, prefix or
   substring.
   When the question also asks what callers do, `include_evidence: true`
   adds verified excerpts to incoming `find_references` rows. Read the full
   callable with `get_source` if the excerpt does not show the condition.
3. **Narrow before you read.** Every row carries repository,
   repository-relative path, qualified name and a line range, and every tool
   accepts that triple in place of a stable key: build the next call out of
   the answer just received. `get_symbol` returns one symbol's package,
   signature, visibility and line range for `245` tokens; `get_source` returns
   the code for `788`. When a signature settles it, do not pay for the body.
   `get_file_outline` reads the declarations of a file or a directory without
   opening it, and `get_source` answers in prose rather than JSON and takes a
   list of selectors, so one call reads several declarations.
   To open a reference row's callable, pass its `repository`, `file_path` as
   `path` and `start_line` as `line`. This is the declaration start, not the
   use site. Take `publication` from the same single-profile `find_references`
   response (detailed or with evidence) and use that profile for `get_source`.
   Outside indexed callables, read the file.
   If the publication changed, rerun the reference query for a fresh position.
   If the file changed, follow the freshness checks below or read it directly;
   do not call a direct read graph-verified.
4. **Follow the edges.** `find_references` for direct incoming or outgoing
   references, `find_implementations` for typed implementations (declared and
   structural TypeScript, with generation and completeness),
   `trace_dependencies` for bounded dependency paths,
   `find_cross_repo_consumers` for consumers in another repository, and
   `get_blast_radius` for bounded impact analysis. Read the last one's
   `coverage` carefully: `exact` and `candidate` count consumers of the symbol
   asked for, while `package_level` counts dependencies on the provider
   package, which prove nothing about that symbol. A failure that named no
   symbol belongs to the package, and the response says so itself: its
   unresolved rows and its `completeness.invisible_scopes` carry
   `requested_package` rather than attributing the failure to every symbol
   that package exports.
5. **Read `completeness` before concluding.** A verdict of `LOWER_BOUND` means
   the answer is a floor: `invisible_scopes` names what could not be seen
   (grouped by reason, with the packages listed; `view: "full"` has one row
   with its detail per scope), and `fallback` names the paths and the pattern
   to grep instead. This is the one
   step that never costs an extra call, because it is already in the response
   you have.
6. **`list_repositories` when you do not know the repository name**, and not
   as a matter of course. Repository names are case sensitive: two
   repositories whose names differ only in case are two repositories.
7. **`graph_status` once before using graph evidence for a target checkout**,
   even when the answer does not yet look stale. The cost guidance above
   applies to repeat calls within the same attested session. It reports the
   snapshot, its age, repository coverage and
   whether a repository moved since it was indexed. Treat it as a freshness
   gate: the target checkout needs a matching `repository_freshness` row with
   `moved: false` and a `current_commit`, plus `content_freshness.state: fresh`
   whose generation equals `snapshot_id`. If any condition is missing, `stale`,
   `unverified` or `unavailable`, send the visible preamble and call
   `start_index_project` for the target checkout through the client's approval
   flow, then poll `get_index_status` until it completes or fails.
   When it succeeds, call `graph_status` again and use graph evidence only from
   the attested generation. If a normal server session began with no published
   graph, only the three indexing controls were exposed: reconnect after it
   publishes before that `graph_status` call. Introspection is
   different: `kivgraph serve --introspection` sets
   `ExposeUnavailableTools: true` and exposes the complete catalog, so in that
   mode call `graph_status` without reconnecting.
   Content freshness attests the default
   profile only. A non-default profile or aggregate response deliberately omits it; its
   `snapshot_id` is not a substitute. Name that limitation and inspect only
   directly relevant files instead of claiming fresh graph evidence. If the
   checkout is not registered, obtain its `start_index_project` arguments from
   its local project manifests; do not invent a repository name or language list.
   If approval is denied, the tool is absent, or indexing fails, name that
   limitation, then inspect only the directly relevant files. Never present a
   graph from another checkout as evidence for the target branch.

Python, Dart, Java, C# and Mojo notes:

- Python facts from the bundled AST worker are `CANDIDATE`; do not upgrade them
  to `EXACT` from a matching name. `analyzer_mode: exact` requires the
  Pyright-compatible LSP adapter or another configured producer that emits the
  versioned semantic payload; only that producer may provide exact facts.
- Dart facts come from the Dart Analysis Server. Local project navigation is
  authoritative, while imports outside the indexed project may be
  `UNRESOLVED`.
- Java facts come from the SCIP index `scip-java` emits, which is produced by
  `javac` itself, so their targets are type-checked. The JDK and every
  dependency outside the indexed repositories stay `UNRESOLVED`: they are not
  in the graph, and an edge to them would claim a declaration nobody observed.
  A member the compiler synthesises -- a `record` accessor -- is referenced
  without ever being declared, and is reported `DEFINITION_NOT_INDEXED` rather
  than as an unresolved import.
- Java `IMPLEMENTS`, `EXTENDS` and `OVERRIDES` come from SCIP relationships,
  which the compiler states on the declaration rather than at a use. Their
  evidence is the declaring name's range, and they always point up: from the
  subtype to its supertype, from the overriding member to the overridden one.
  A supertype outside the indexed repositories -- `java.lang.Enum` under every
  enum -- produces no edge and no unresolved row, because nothing in the source
  says it.
- C# facts come from `scip-dotnet`, which drives Roslyn, so they are
  type-checked too. Two differences from Java are declared, not accidental:
  every type relation is `EXTENDS` rather than `IMPLEMENTS`, because the
  producer does not say whether a target is an interface; and declaration
  spans are reconstructed from position, because it emits no enclosing range.
  Sources under `obj/` and `bin/` are build output and are not in the graph.
- Indexing Java or C# **builds** the code, and the build never runs inside the
  repository: Kivgraph materialises the working tree elsewhere and removes it
  afterwards, so a pass leaves the repository exactly as it found it.
- Mojo uses the SDK's `mojo-lsp-server`. References are resolved at each use,
  not by asking a declaration for its incoming references: the SDK's reverse
  lookup can miss callers in another file. Relations are `CANDIDATE` and
  coverage is a lower bound because diagnostics may arrive after analysis.
  External targets are not proof of an indexed provider.

## Choosing a view

Every query tool takes `view`, which is the granularity of the answer and never
which facts it holds:

- `compact`, the default: rows grouped by file, and whatever every row shares
  -- `repository`, `kind`, `edge_kind`, `confidence`, `provenance` -- stated
  once in the header instead of on every row. An entry reads
  `qualified_name@line` for a reference, which is a point, and
  `qualified_name@start-end` for a declaration that spans lines; it becomes an
  array when that row carries a column the page could not hoist. A row drops
  the repository when the header states it, so the triple is the header's
  repository plus the row's `path:line`.
- `files`, on `find_references` and `get_file_outline`: only which files hold
  the facts and how many each holds. It is the shape of "which files call this".
- `full`: one row per fact with every field spelled out. Ask for it when a
  client parses fixed field names.

`get_blast_radius` reports invocable symbols by default. Local variables and
fields are traversal noise -- on one real query 48 of the first 50 rows were
local variables -- and `kinds` brings them back.

A page also tries a second grouping tier: when a column cannot hoist to the
header because one row disagrees, `find_symbol`, `find_references`,
`trace_dependencies`, `get_blast_radius`, `get_file_outline` and
`find_cross_repo_consumers` try grouping the page by whatever exact tuple of
the remaining columns each row still shares, so that tuple is stated once per
group instead of once per row. When present, `results.groups` replaces the
flat field (`symbols`, `files` or `consumers`) rather than sitting beside it;
each group is its own small header followed by rows in the tool's normal
shape. The response always measures both the flat and the grouped form and
serves whichever is smaller, so a page where nothing repeats -- most
`trace_dependencies` fan-out -- stays flat. Read a group's header the same way
as the page's: a column stated there applies to every row inside it, and a
column still absent from both stays on the row.

## Reading `graph_status`

`status`, `snapshot_id` and `snapshot_age_ms` are what say whether a graph is
being served. Read those.

`storage` and `worker` answer `not_applicable` in a `serve` process, with the
reason: the server responds from the published snapshot and never opens the
database or runs the TypeScript worker. That is not a misconfiguration.

`metrics` reports only what this process measured. `metrics.queries` is
present; the index, snapshot, worker and storage sections are absent unless
the same process performed that work, because a section full of zeros reads
exactly like an empty graph.

## Evidence rules

- Treat the snapshot as a projection of the canonical graph, not as a reason
  to invent facts.
- Distinguish `EXACT`, `CANDIDATE`, and `UNRESOLVED`; never upgrade a candidate
  or unresolved result based only on a matching name, path, alias, or text.
- Preserve repository, language, file, position, reason, and detail when
  reporting an unresolved result.
- Include the relevant stable key, repository, file path, and snapshot age in
  explanations when they make the result auditable.
- Respect result limits and cursors. Narrow the query instead of pretending a
  truncated response is complete.
- If the snapshot is missing or stale for the requested question, say so and
  ask for a local re-index when appropriate; do not read LadybugDB directly
  through MCP.

## Reading an unresolved reason

Unresolved references are facts about the workspace, not defects of the tool.
Report the reason rather than concluding that coverage is broken:

- `MODULE_PROVIDER_NOT_FOUND`, `PACKAGE_PROVIDER_NOT_FOUND`: nothing
  registered provides that module or package. Either the provider is not in
  the registry, or the consumer reads it from a build output that does not
  exist yet.
- `PROVIDER_SOURCE_UNAVAILABLE`, `DECLARATION_SOURCE_NOT_MAPPED`: the provider
  is known but nothing names the source behind its declaration artifact —
  neither a declaration map, nor its own project roots, nor a registered
  repository declaring the package name of the installed copy. A package that
  ships `dist` without sources and without a map, and that no indexed
  repository declares, looks like this. A provider that merely lacks the map
  does not: its own checker places the export, and the edge is graded
  `EXACT_PACKAGE_MAPPED` rather than `EXACT_TYPECHECKED`. Neither does an
  installed copy whose package name a registered repository declares — the
  source is reached by name, and the edge is graded the same way. A version
  skew shows up here: when the workspace source no longer exports the name the
  installed artifact does, the reference stays unresolved rather than falling
  back to the artifact.
- `MODULE_NOT_LOADED`: the Go loader could not read that module, usually
  because its dependencies were never downloaded. The repository's facts are
  absent on purpose. `go mod download` in it and reindexing is the fix.
- `PACKAGE_NOT_BUILDABLE`: build constraints selected no file. A tag the index
  does not set is a configuration answer, not a missing symbol.
- `UNCLAIMED_FILE_WITHOUT_PROJECT`: a TypeScript file no project claims was
  offered to the engine and it resolved no project for it at all, not even the
  inferred one. Nothing it declares or uses is in the graph. Only a pass with
  `typescript.include_unclaimed_sources` on can produce it.
- `PYTHON_ANALYZER_UNAVAILABLE`: exact Python mode was requested but the
  configured Pyright-compatible server or semantic producer was unavailable;
  switch to fallback mode only when candidate facts are acceptable.
- In exact Python mode, `LOCAL_BINDING_NOT_INDEXED` means every definition
  returned by the analyzer is a deliberately omitted binding, such as a
  parameter. A call through that parameter does not identify a callee.
  `LOCAL_TARGET_NOT_INDEXED` means the analyzer navigated inside indexed
  source but the producer cannot establish a published target or prove all
  destinations are omitted bindings. Investigate these sites before changing
  coverage. `AMBIGUOUS_DEFINITION` means the alternatives did not establish
  one target; do not select the first or count this as an exact reference.
  `EXTERNAL_DEFINITION` means the analyzer located a definition outside the
  indexed sources (including a verified overload family). Unlike
  `NAME_NOT_RESOLVED`, this gives a provider location. It is not an edge to
  a published symbol; do not count it as an internal caller or dependency.
- `PYTEST_FIXTURE_LOCAL_DEFINITION` and `PYTEST_FIXTURE_EXTERNAL_DEFINITION`
  identify where Pyright navigates after supplying a statically selected
  pytest fixture's type. The original source did not establish the target
  on its own. Use the location to investigate; neither reason is an
  `EXACT_TYPECHECKED` edge or proof of a particular runtime dispatch.
- `TESTINFRA_EXTERNAL_DEFINITION` identifies a provider declaration reached
  through the Testinfra host contract. It does not select a guest-specific
  implementation of a dynamic module such as `host.package`.
- `LOCAL_CONSTRUCTION_DEFINITION` points to a published member when static
  evidence connects the receiver to its construction in indexed source.
  Like fixture diagnostics, this is a navigation aid, not an exact call edge.

A repository registered as TypeScript that declares no named package with a
project contributes nothing to the graph; a `package.json` beside loose
sources is not one. The index reports it by name. A package that ships
JavaScript declares its project with a `jsconfig.json`, read as a tsconfig
whose `allowJs` is implied.

Rust reasons name the crate registry or the analyzer that produced the index:

- `CRATE_PROVIDER_NOT_FOUND`, `CRATE_VERSION_MISMATCH`,
  `AMBIGUOUS_CRATE_PROVIDER`: no registered repository provides that crate at
  that version, or several do. The standard library is the common case and is
  never an edge.
- `WORKSPACE_NOT_LOADED`, `ANALYZER_UNAVAILABLE`: `rust-analyzer` could not
  read the Cargo workspace, or is not installed. Rust facts are absent on
  purpose and the rest of the graph is published.
- `DEFINITION_NOT_INDEXED`: the grammar sees a declaration the analyzer did
  not index, which is how a hole in Rust coverage becomes visible.
- `TARGET_NOT_BUILDABLE`, `MACRO_EXPANSION_DISABLED`: the build configuration
  selected no file of that crate, or macros were not expanded. Both are
  configuration answers, not missing symbols.

Rust `IMPLEMENTS`, `EXTENDS` and `OVERRIDES` come from the shape of the code,
not from the analyzer's relationship data, which is always empty: the ends are
the symbols the analyzer resolved in an `impl` header or a trait bound. An
implementation the grammar cannot see -- one a macro generated -- is therefore
absent rather than guessed.

Naming a Rust function is not calling it, and the graph keeps the three shapes
apart: `PASSES_AS_CALLBACK` for an argument, `ASSIGNS_FUNCTION` for a binding
or a literal field, `RETURNS_FUNCTION` for the result of a body. A target that
is not callable, or that another repository publishes, stays `REFERENCES`: ask
for `REFERENCES` too when a search for callers of a Rust function looks empty.

## Indexing

`index_project` and `start_index_project` are the two mutating tools. Both
require explicit user approval. Pass every repository together in their shared
`projects` array so the whole graph is rebuilt once.
Their optional string `profile` selects that graph and creates the profile when
it does not exist. Prefer `start_index_project`: it returns an `operation_id`
immediately, and `get_index_status` reports `working`, `completed` or `failed`
without holding one tool call open for the rebuild. Ask for confirmation first,
and never claim success until the status carries the published generation and
snapshot.

Clients with MCP form elicitation are prompted by the server. Codex uses its
native tool-approval prompt instead, then sends `confirmed: true`; clients with
only URL elicitation use the same explicit fallback.

- Pass every project in one call through `projects`. A rebuild resolves
  cross-repository edges over the complete fact set, so it costs the whole
  corpus whatever was added: eleven separate calls build eleven graphs and
  keep the last one.
- Poll the returned `operation_id` only for `start_index_project`; the
  synchronous `index_project` returns the completed publication directly.
- Poll `get_index_status` using the exact `operation_id` returned by
  `start_index_project`. Never retry the mutation because a status poll failed:
  that would start the whole rebuild again. The synchronous compatibility tool
  reports `notifications/progress` per unit of work, but clients are not
  required to extend their timeout when those notifications arrive.
- Reindexing after a change is much cheaper than the first pass: unindexed
  work is served from the fact cache, and only the units whose inputs changed
  are analysed again.

Read-only tools must not register projects, edit source files, or change graph
state.
