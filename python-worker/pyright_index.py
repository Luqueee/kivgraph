#!/usr/bin/env python3
"""Emit Kivgraph facts using a Pyright-compatible LSP server.

AST supplies stable source occurrences and the language server resolves them.
No exact edge is emitted unless the server returns a declaration inside the
indexed source set. The bundled AST worker remains the explicit fallback.
"""

import argparse
import ast
from bisect import bisect_left
from io import StringIO
import json
import os
import os.path
import pathlib
import re
import shlex
import shutil
import subprocess
import sys
import tokenize
from unicodedata import normalize
import urllib.parse


def uri(path):
    return pathlib.Path(path).resolve().as_uri()


def starts(text):
    result = [0]
    for index, char in enumerate(text):
        if char == "\n":
            result.append(index + 1)
    return result


def utf16_column(text, offset):
    line_start = text.rfind("\n", 0, offset) + 1
    return len(text[line_start:offset].encode("utf-16-le")) // 2


def offset_at(text, line, character):
    line_starts = starts(text)
    if line < 0 or line >= len(line_starts):
        return 0
    index = line_starts[line]
    remaining = character
    while index < len(text) and text[index] != "\n" and remaining > 0:
        remaining -= 2 if ord(text[index]) > 0xFFFF else 1
        index += 1
    return index


def point(node, line_starts, text):
    line = max(1, getattr(node, "lineno", 1))
    column = max(0, getattr(node, "col_offset", 0))
    start = line_starts[min(line - 1, len(line_starts) - 1)] + column
    end_line = max(line, getattr(node, "end_lineno", line))
    end_column = getattr(node, "end_col_offset", column)
    end = line_starts[min(end_line - 1, len(line_starts) - 1)] + end_column
    return {"startLine": line, "startColumn": column, "start": start,
            "endLine": end_line, "endColumn": end_column, "end": end}


# attribute_point spans the member name of `box.get`, not the whole expression:
# the occurrence being resolved is `get`, and its evidence has to say where that
# is. Python records the end of the attribute node at the end of its name, so
# the name starts that many characters earlier on that line.
def attribute_point(node, line_starts, text):
    end_line = max(1, getattr(node, "end_lineno", getattr(node, "lineno", 1)))
    end_column = max(0, getattr(node, "end_col_offset", 0))
    column = max(0, end_column - len(node.attr))
    base = line_starts[min(end_line - 1, len(line_starts) - 1)]
    return {"startLine": end_line, "startColumn": column, "start": base + column,
            "endLine": end_line, "endColumn": end_column, "end": base + end_column}


def module_name(root, path):
    relative = pathlib.Path(path).relative_to(root).with_suffix("")
    parts = list(relative.parts)
    if parts and parts[-1] == "__init__":
        parts.pop()
    return ".".join(parts) or root.name


def split_command(command):
    """Split a configured command line the way its own platform would.

    shlex is a POSIX shell lexer, and a POSIX shell treats a backslash as an
    escape. On Windows it is the path separator, so the default mode deletes
    every one of them: measured on the host, `C:\\tools\\node\\pyright-langserver`
    comes back as `C:toolsnodepyright-langserver`. Any configured analyser on a
    Windows machine was therefore unrunnable, and the loader reported it as the
    analyser being unavailable rather than as the path having been eaten.

    posix=False keeps the backslashes and also keeps the quotation marks inside
    the token, so a quoted path -- which is the normal case under
    "Program Files" -- has to be unwrapped here.
    """
    if os.name != "nt":
        return shlex.split(command)
    fields = []
    for field in shlex.split(command, posix=False):
        if len(field) > 1 and field[0] == '"' and field[-1] == '"':
            field = field[1:-1]
        fields.append(field)
    return fields


def resolve_program(program):
    """Return the file a platform would actually run for this name.

    CreateProcess searches PATH but does not append PATHEXT, so a bare
    `pyright-langserver` raises FileNotFoundError on Windows even though
    `pyright-langserver.CMD` is right there on the PATH -- which is exactly how
    npm installs it. shutil.which does consult PATHEXT, and the path it
    returns starts fine.

    A name that already resolves, or that names an existing file, is left
    alone: the caller may have configured something which is not on the PATH at
    all.
    """
    if os.path.isfile(program):
        return program
    return shutil.which(program) or program


def venv_location(root, parent, name):
    if not parent or name in {"", ".", ".."} or any(char in name for char in "/\\:\0"):
        return None
    if "\0" in parent or parent.startswith("~") or "${" in parent:
        return None
    try:
        environment = pathlib.Path(os.path.abspath(root / parent / name)).resolve()
    except (OSError, RuntimeError):
        return None
    return environment if environment != root else None


def basedpyright_site_packages(environment):
    if environment is None:
        return ()
    found = []
    preferred = f"python{sys.version_info.major}.{sys.version_info.minor}"
    for lib in dict.fromkeys(environment / name for name in ("lib", "lib64", "Lib")):
        try:
            if not lib.is_dir():
                continue
            site = lib / "site-packages"
            if not site.is_dir():
                versions = (entry.name for entry in lib.iterdir()
                            if re.fullmatch(r"python3\.\d+", entry.name)
                            and (entry / "site-packages").is_dir())
                version = min(versions, key=lambda version: (version != preferred, version), default=None)
                if version is None:
                    continue
                site = lib / version / "site-packages"
            resolved = site.resolve()
            if resolved not in found:
                found.append(resolved)
        except (OSError, RuntimeError):
            continue
    return tuple(found)


class LSP:
    def __init__(self, command, root, environment, site_packages):
        fields = split_command(command) or ["pyright-langserver"]
        self.settings = {}
        if environment is not None and pathlib.Path(fields[0]).stem.casefold() == "pyright-langserver":
            # Pyright can read literal .pth paths statically. A non-executable directory
            # prevents its Python probe from executing .pth hooks or sitecustomize.
            analysis = {"extraPaths": [site.as_uri() for site in site_packages],
                        "autoSearchPaths": True, "useLibraryCodeForTypes": False}
            if environment.is_relative_to(root):
                analysis["exclude"] = ["**/node_modules", "**/__pycache__", "**/.*",
                                       environment.relative_to(root).as_posix()]
            self.settings["python"] = {"pythonPath": pathlib.Path(sys.base_prefix).as_uri(),
                                       "analysis": analysis}
        if "--stdio" not in fields:
            fields.append("--stdio")
        fields[0] = resolve_program(fields[0])
        self.process = subprocess.Popen(fields, stdin=subprocess.PIPE,
                                         stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.next_id = 1
        # Hierarchical document symbols, declared: without this capability
        # Pyright answers with the flat SymbolInformation[] shape, which carries
        # no children, and visit() below derives every qualified name from the
        # module prefix. Two methods of two classes in one file then collapse
        # onto one qualified name -- `Vehicle.drive` and `Car.drive` both become
        # `pkg.models.drive` -- and the canonical set is refused for defining a
        # symbol twice.
        initialized = self.request("initialize", {
            "processId": None, "rootUri": uri(root),
            "capabilities": {
                "workspace": {"configuration": bool(self.settings)},
                "textDocument": {"documentSymbol": {"hierarchicalDocumentSymbolSupport": True}}},
            "workspaceFolders": [{"uri": uri(root), "name": root.name}]})
        self.supports_references = bool((initialized or {}).get("capabilities", {}).get("referencesProvider"))
        self.notify("initialized", {})

    def notify(self, method, params):
        self._write({"jsonrpc": "2.0", "method": method, "params": params})

    def request(self, method, params):
        request_id = self.next_id
        self.next_id += 1
        self._write({"jsonrpc": "2.0", "id": request_id, "method": method, "params": params})
        while True:
            message = self._read()
            if "method" in message and "id" in message:
                reply = {"jsonrpc": "2.0", "id": message["id"]}
                if message["method"] == "workspace/configuration":
                    reply["result"] = [self.settings.get(item.get("section"))
                                       for item in message["params"]["items"]]
                else:
                    reply["error"] = {"code": -32601, "message": "Method not supported"}
                self._write(reply)
                continue
            if message.get("id") != request_id:
                continue
            if "error" in message:
                raise RuntimeError(f"LSP {method}: {message['error']}")
            return message.get("result")

    def _write(self, message):
        body = json.dumps(message, separators=(",", ":")).encode()
        self.process.stdin.write(f"Content-Length: {len(body)}\r\n\r\n".encode() + body)
        self.process.stdin.flush()

    def _read(self):
        headers = {}
        while True:
            line = self.process.stdout.readline()
            if not line:
                raise RuntimeError("Python language server closed its output")
            line = line.decode("ascii").strip()
            if not line:
                break
            key, value = line.split(":", 1)
            headers[key.lower()] = value.strip()
        body = self.process.stdout.read(int(headers["content-length"]))
        return json.loads(body)

    def close(self):
        try:
            self.notify("exit", None)
        finally:
            self.process.kill()


def position(text, offset):
    return {"line": text.count("\n", 0, offset),
            "character": utf16_column(text, offset)}


def path_from_uri(value):
    """Turn a file URI back into a path this platform can open.

    The URI path is not the file path on Windows. `file:///c%3A/x/main.py`
    parses to `/c%3A/x/main.py`: a leading slash before the drive, the colon
    percent-encoded, and the separators the wrong way round. Nothing in
    `contents` matches that, so every declaration the language server returned
    looked like one outside the indexed source set and the worker emitted no
    exact edge at all -- measured on the host as 23 symbols and 0 references,
    with pyright answering correctly the whole time and 63 occurrences
    recorded as TARGET_NOT_INDEXED against a detail of
    `\\c:\\...\\contracts.pyi`.

    urllib.request.url2pathname is the documented inverse and is not enough on
    its own: it looks for the drive before unquoting, so `%3A` hides it and the
    leading slash survives. Unquoting first is what makes the drive visible,
    and it is safe here because a file URI encodes every literal percent.
    """
    parsed = urllib.parse.urlparse(value or "")
    path = urllib.parse.unquote(parsed.path or "")
    if os.name == "nt":
        path = path.replace("/", os.sep)
        # `\c:\x` -- a rooted path whose first component is a drive. The slash
        # is the URI's, not the file system's.
        if len(path) > 2 and path[0] == os.sep and path[2] == ":":
            path = path[1:]
    return os.path.normpath(path) if path else path


def compare_path(path):
    """The one spelling this worker compares paths by.

    Windows file names are case-insensitive and the language server does not
    use the same case we do: it answers `c:\\kivgraph\\...` where the walk
    produced `C:\\kivgraph\\...`. Comparing those as strings is comparing
    two spellings of one file and concluding they are two files.

    On POSIX normcase is the identity, so this is abspath and nothing else.
    """
    return os.path.normcase(os.path.abspath(path))


def definition_location(location):
    document = location.get("uri") or location.get("targetUri", "")
    path = path_from_uri(document) if document.startswith("file:") else ""
    selection = location.get("targetSelectionRange") or location.get("range") or {}
    start = selection.get("start")
    key = (compare_path(path), start["line"], start["character"]) if path and start else None
    return path, key, document


def in_environment(path, site_packages):
    if any(path.is_relative_to(directory) for directory in site_packages):
        return True
    # Native Pyright also finds virtual environments without translated settings.
    for directory in path.parents:
        if directory.name != "site-packages":
            continue
        library = directory.parent
        if library.name.startswith("python"):
            library = library.parent
        environment = library.parent
        if library.name.lower() in {"lib", "lib64"} and (
                environment.name in {".venv", "venv"} or (environment / "pyvenv.cfg").is_file()):
            return True
    return False


# A quoted annotation is source like any other: `def f(ctx: "Context")` uses
# Context exactly as the unquoted form does, and so does `t.cast("Context", x)`.
# Read as a string constant it is no occurrence at all -- no edge and no
# unresolved row -- and a declaration used only that way was answered as used by
# nobody, with a verdict of COMPLETE.
def is_quoted_annotation(node):
    return isinstance(node, ast.Constant) and isinstance(node.value, str) and is_type_position(node)


# quoted_names yields the names a quoted annotation uses, with where each one is
# in the file. Only a plain one-line ASCII literal is read: anything else -- a
# prefix, an escape, a concatenation -- would put the offsets somewhere the name
# is not, and an occurrence with the wrong evidence is worse than none.
def quoted_names(node, text, start):
    value = node.value
    if not value.isascii() or "\n" in value or text[start:start + 1] not in ("'", '"'):
        return
    if text[start + 1:start + 1 + len(value)] != value:
        return
    try:
        tree = ast.parse(value, mode="eval")
    except SyntaxError:
        return
    for inner in ast.walk(tree):
        for child in ast.iter_child_nodes(inner):
            child.parent = inner
        if isinstance(inner, (ast.Name, ast.Attribute)):
            kind = "TYPE_USES" if is_type_position(inner) else "REFERENCES"
            if isinstance(inner, ast.Name):
                yield inner.id, start + 1 + inner.col_offset, kind
            else:
                yield inner.attr, start + 1 + inner.end_col_offset - len(inner.attr), kind
        elif is_quoted_annotation(inner):
            yield from quoted_names(inner, text, start + 1 + inner.col_offset)


def span(text, start, length):
    line_start = text.rfind("\n", 0, start) + 1
    line = text.count("\n", 0, start) + 1
    column = start - line_start
    return {"startLine": line, "startColumn": column, "start": start,
            "endLine": line, "endColumn": column + length, "end": start + length}


def is_type_position(node):
    part = child = node
    parent = getattr(child, "parent", None)
    while isinstance(parent, (ast.Attribute, ast.Subscript, ast.Tuple, ast.List, ast.BinOp)):
        if isinstance(parent, ast.Subscript) and child is parent.slice:
            head = parent.value
            name = head.id if isinstance(head, ast.Name) else getattr(head, "attr", "")
            # Literal has only values; Annotated has a type followed by metadata.
            if name == "Literal" or (
                    name == "Annotated" and isinstance(child, ast.Tuple) and
                    (not child.elts or part is not child.elts[0])):
                return False
        part, child, parent = child, parent, getattr(parent, "parent", None)
    if isinstance(parent, ast.Expression):
        return True
    if isinstance(parent, (ast.arg, ast.AnnAssign)):
        return parent.annotation is child
    if isinstance(parent, (ast.FunctionDef, ast.AsyncFunctionDef)):
        return parent.returns is child
    if isinstance(parent, ast.ClassDef):
        return child in parent.bases
    if isinstance(parent, ast.Call) and parent.args and parent.args[0] is child:
        callee = parent.func
        return (callee.id if isinstance(callee, ast.Name) else getattr(callee, "attr", "")) == "cast"
    return False


# is_test_path is internal/testpath.Is, the one rule that says a path is a test
# file. It is written twice because this worker has to decide what to read
# before the graph exists, and a test in internal/pythonloader holds the two to
# the same answer over a corpus of paths. With a rule of its own the worker
# left `test_models.py` in the graph as production code while `exclude_tests`
# filtered it as a test.
TEST_DIRECTORIES = {"test", "tests", "__tests__", "spec", "specs", "integration_test"}


def is_test_path(relative):
    normalized = relative.lower()
    directory, _, base = normalized.rpartition("/")
    if (base.endswith(("_test.go", "_test.py", "_test.dart")) or
            (base.startswith("test_") and base.endswith(".py")) or base == "conftest.py" or
            ".test." in base or ".spec." in base):
        return True
    original = relative.rpartition("/")[2]
    stem, dot, extension = original.rpartition(".")
    if dot and extension in {"java", "cs"} and stem.endswith(("Test", "Tests")):
        return True
    if any(component in TEST_DIRECTORIES for component in directory.split("/")):
        return True
    return "/src/it/" in "/" + directory + "/"


def symbol_kind(value):
    # LSP SymbolKind values are fixed by the protocol. Keeping this mapping
    # here makes symbol IDs stable across Pyright and BasedPyright.
    return {2: "module", 3: "namespace", 5: "class", 6: "method",
            7: "property", 8: "field", 9: "constructor", 10: "enum",
            11: "interface", 12: "function", 13: "variable",
            14: "constant", 22: "enum_member", 23: "struct",
            26: "type_parameter"}.get(value, "symbol")


# Directories that hold no source of this repository: a dependency tree, an
# environment, or what git keeps.
SKIPPED_DIRECTORIES = {".git", ".venv", "venv", "__pycache__", ".tox", "node_modules"}


def other_checkout(directory):
    """Another Git checkout below the root: a clone or a linked worktree. A
    submodule is not one. The same rule as internal/checkout.IsOtherCheckout."""
    marker = os.path.join(directory, ".git")
    if os.path.islink(marker):
        return False
    if os.path.isdir(marker):
        candidate = True
    elif os.path.isfile(marker):
        try:
            with open(marker, encoding="utf-8", errors="replace") as handle:
                pointer = handle.read(4096).strip()
        except OSError:
            return False
        candidate = pointer.startswith("gitdir:")
    else:
        return False
    return candidate and not enclosing_repository_lists_submodule(directory)


def enclosing_repository_lists_submodule(directory):
    """Whether the nearest enclosing repository lists directory in its
    .gitmodules, which makes directory a submodule rather than a checkout: a
    submodule has the same two forms of `.git` a clone and a worktree have."""
    ancestor = os.path.dirname(directory)
    while not os.path.lexists(os.path.join(ancestor, ".git")):
        parent = os.path.dirname(ancestor)
        if parent == ancestor:
            return False
        ancestor = parent
    gitmodules = os.path.join(ancestor, ".gitmodules")
    if os.path.islink(gitmodules) or not os.path.isfile(gitmodules):
        return False
    relative = os.path.relpath(directory, ancestor).replace(os.sep, "/")
    try:
        with open(gitmodules, encoding="utf-8", errors="replace") as handle:
            lines = handle.read().splitlines()
    except OSError:
        return False
    for line in lines:
        line = line.strip()
        if not line or line[0] in "#;":
            continue
        key, separator, value = line.partition("=")
        if not separator or key.strip().lower() != "path":
            continue
        if os.path.normpath(value.strip()).replace(os.sep, "/") == relative:
            return True
    return False


def source_files(root, environment):
    """The Python files below root, in path order, without entering a skipped
    directory: listing everything and filtering read every file of
    node_modules, and indexed the Python some packages ship there."""
    found = []
    skipped_environment = os.path.normcase(environment) if environment is not None else None
    for directory, names, files in os.walk(root):
        names[:] = [name for name in names
                    if name not in SKIPPED_DIRECTORIES
                    and (skipped_environment is None
                         or os.path.normcase(os.path.join(directory, name)) != skipped_environment)
                    and not other_checkout(os.path.join(directory, name))]
        # A named pipe called `x.py` is listed too, and reading one blocks.
        found.extend(pathlib.Path(directory, name) for name in files
                     if name.endswith((".py", ".pyi")) and os.path.isfile(os.path.join(directory, name)))
    return sorted(found)


def unicode_offsets(text):
    """Map string boundaries to UTF-8 byte offsets (ASCII is the identity)."""
    offsets = [0]
    for char in text:
        offsets.append(offsets[-1] + len(char.encode("utf-8")))
    return offsets


CAPTURE_BINDINGS = (ast.ExceptHandler,)
if sys.version_info >= (3, 10):
    CAPTURE_BINDINGS += (ast.MatchAs, ast.MatchStar, ast.MatchMapping)


def local_binding_scope(node):
    while hasattr(node, "parent"):
        child, node = node, node.parent
        if isinstance(node, ast.comprehension) and child is node.target:
            return node
        if isinstance(node, ast.Lambda) and child is node.body:
            return node
        # A definition's defaults, bases and decorators run in its outer scope.
        if isinstance(child, ast.stmt):
            if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
                return node
            if isinstance(node, ast.ClassDef):
                return None
    return None


def record_local_bindings(tree, text, lines, path_key, omitted_bindings):
    def offset(line, column):
        return lines[line - 1] + column

    tokens = None

    def spelled_binding(node, name):
        nonlocal tokens
        if tokens is None:
            tokens = [(offset(*token.start), token.string)
                      for token in tokenize.generate_tokens(StringIO(text).readline)
                      if token.type == tokenize.NAME or token.string in {"*", "**"}]
        if isinstance(node, ast.arg):
            i = bisect_left(tokens, (offset(node.lineno, node.col_offset),)) - 1
            if i >= 0 and tokens[i][1] == name:
                return tokens[i][0]
            return None
        if isinstance(node, ast.ExceptHandler):
            # The first name token after the type and any enclosing parens is `as`.
            i = bisect_left(tokens, (offset(node.type.end_lineno, node.type.end_col_offset),))
            if i + 1 >= len(tokens) or tokens[i][1] != "as":
                return None
            i += 1
        else:
            # A capture's own name is the last name in its pattern, even for **rest.
            i = bisect_left(tokens, (offset(node.end_lineno, node.end_col_offset),)) - 1
        if i >= 0 and tokens[i][0] >= offset(node.lineno, node.col_offset):
            if normalize("NFKC", tokens[i][1]) == name:
                return tokens[i][0]
        return None

    global_names, nonlocal_names = {}, {}
    candidates = []
    stack = [tree]
    while stack:
        node = stack.pop()
        for child in ast.iter_child_nodes(node):
            child.parent = node
            stack.append(child)
        if isinstance(node, ast.arg):
            scope = node.parent.parent
            candidates.append((scope, node.arg, offset(node.lineno, node.col_offset)))
            if node is node.parent.vararg or node is node.parent.kwarg:
                stars = spelled_binding(node, "*" if node is node.parent.vararg else "**")
                if stars is not None:
                    candidates.append((scope, node.arg, stars))
            continue
        if isinstance(node, (ast.Global, ast.Nonlocal)):
            scope = local_binding_scope(node)
            if scope is not None:
                names = nonlocal_names if isinstance(node, ast.Nonlocal) else global_names
                names.setdefault(scope, set()).update(node.names)
            continue
        if isinstance(node, ast.Name) and isinstance(node.ctx, ast.Store):
            name, start = node.id, offset(node.lineno, node.col_offset)
        elif isinstance(node, CAPTURE_BINDINGS):
            name = getattr(node, "name", None) or getattr(node, "rest", None)
            if not name:
                continue
            start = None
        else:
            continue
        scope = local_binding_scope(node)
        if scope is not None:
            if start is not None or (start := spelled_binding(node, name)) is not None:
                candidates.append((scope, name, start))

    # A global/nonlocal statement can follow another binding in the AST walk.
    own_bindings = set() if nonlocal_names else None
    nonlocal_writes = []
    for scope, name, start in candidates:
        if name in global_names.get(scope, ()):
            continue
        if name in nonlocal_names.get(scope, ()):
            nonlocal_writes.append((scope, name, start))
            continue
        omitted_bindings.add((path_key, start))
        if own_bindings is not None:
            own_bindings.add((scope, name))
    for scope, name, start in nonlocal_writes:
        # A name alone does not prove which enclosing scope binds it.
        if (local_binding_scope(scope), name) in own_bindings:
            omitted_bindings.add((path_key, start))


def type_checking_if(node):
    return (isinstance(node, ast.If) and isinstance(node.test, ast.Name)
            and node.test.id == "TYPE_CHECKING")


def runtime_class_bindings(tree):
    if tree is None or not any(type_checking_if(stmt) and stmt.orelse for stmt in tree.body):
        return 0, {}
    guard_import = next((alias for stmt in tree.body
                         if isinstance(stmt, ast.ImportFrom) and stmt.level == 0 and stmt.module == "typing"
                         for alias in stmt.names if alias.name == "TYPE_CHECKING" and not alias.asname), None)
    if guard_import is None:
        return 0, {}
    candidates = {stmt.name: stmt for stmt in tree.body if isinstance(stmt, ast.ClassDef)}
    candidates["TYPE_CHECKING"] = guard_import
    # Pyright can group homonyms in dead code. Exclude competing bindings before asking it.
    for node in ast.walk(tree):
        if isinstance(node, (ast.ClassDef, ast.FunctionDef, ast.AsyncFunctionDef)):
            name = node.name
        elif isinstance(node, ast.alias):
            if node.name == "*":
                return 0, {}
            name = node.asname or node.name.split(".", 1)[0]
        elif isinstance(node, ast.Name) and not isinstance(node.ctx, ast.Load):
            target = node
            while isinstance(target.parent, (ast.Tuple, ast.List, ast.Starred)):
                target = target.parent
            if isinstance(target.parent, ast.comprehension):
                continue  # The eligible generator is checked at the call site.
            name = node.id
        elif isinstance(node, ast.arg):
            name = node.arg
        elif isinstance(node, CAPTURE_BINDINGS):
            name = getattr(node, "name", None) or getattr(node, "rest", None)
        else:
            continue
        if candidates.get(name) is not node:
            candidates.pop(name, None)
    return (guard_import.parent.lineno, candidates) if candidates.pop("TYPE_CHECKING", None) is not None else (0, {})


def runtime_call_guard(node):
    # shortcut: only direct module-level else assignments and their simple generator elements;
    # expand to more shapes only with scope evidence for their additional bindings.
    if not isinstance(node, ast.Name) or not isinstance(node.parent, ast.Call) or node.parent.func is not node:
        return None
    value = node.parent
    if isinstance(value.parent, ast.GeneratorExp) and value.parent.elt is value:
        value = value.parent
        if (len(value.generators) != 1 or not isinstance(value.generators[0].target, ast.Name)
                or value.generators[0].target.id == node.id):
            return None
    stmt = value.parent
    if isinstance(stmt, (ast.Assign, ast.AnnAssign, ast.Expr)) and stmt.value is value:
        guard = stmt.parent
        if type_checking_if(guard) and isinstance(guard.parent, ast.Module) and stmt in guard.orelse:
            return guard
    return None


def range_key(selection):
    start, end = selection["start"], selection["end"]
    return start["line"], start["character"], end["line"], end["character"]


RUNTIME_CALL_ANCHOR_LIMIT = 16  # Per file; never search the graph for an unresolved use.


def local_construction_definitions(root, parsed, symbols, by_location, references, unresolved):
    """Use original constructor evidence; never infer members from an overlay."""
    if not any(row["reason"] == "NAME_NOT_RESOLVED" for row in unresolved):
        return
    published = {row["id"]: row for row in symbols}
    classes = {(row["file"], row["qualifiedName"]): row for row in symbols if row["kind"] == "class"}
    constructors, foreign = {}, set()
    for row in references:
        target = published[row["targetId"]]
        if target["kind"] == "function" and row["file"] != target["file"]:
            foreign.add(target["id"])
        if row["kind"] == "CALLS_DIRECT":
            klass = (target if target["kind"] == "class" else
                     classes.get((target["file"], target["qualifiedName"].rsplit(".", 1)[0]))
                     if target["name"] == "__init__" else None)
            if klass is not None:
                constructors.setdefault(row["file"], {})[row["start"]] = klass
    missing = {}
    for row in unresolved:
        if row["reason"] == "NAME_NOT_RESOLVED" and row["file"] in constructors:
            missing.setdefault(row["file"], {})[row["start"]] = row

    class Source:
        def __init__(self, relative):
            self.path = root / relative
            self.text, self.tree, self.lines = parsed[self.path]
            self.module = _PytestScope(self.path, self.tree.body)
            self.scopes, self.loads, self.writes, self.rebound = {}, {}, {}, set()
            self.dynamic = "*" in self.module.bindings or "__getattr__" in self.module.bindings
            self.calls = constructors.get(relative, {})
            for node in ast.walk(self.tree):
                name = None
                if isinstance(node, ast.Name) and isinstance(node.ctx, ast.Load):
                    self.loads.setdefault(node.id, []).append(node)
                elif isinstance(node, (ast.Global, ast.Nonlocal)):
                    self.rebound.update(node.names)
                elif isinstance(node, ast.Attribute) and not isinstance(node.ctx, ast.Load):
                    name = node.attr
                elif (isinstance(node, ast.Subscript) and not isinstance(node.ctx, ast.Load)
                      and isinstance(node.value, ast.Attribute) and node.value.attr in {"__dict__", "modules"}):
                    self.dynamic = True
                elif isinstance(node, ast.Call):
                    called = getattr(node.func, "id", getattr(node.func, "attr", None))
                    if called in {"exec", "eval", "globals", "locals"}:
                        self.dynamic = True
                    if called in {"setattr", "delattr"} and node.args:
                        first = node.args[0]
                        attr = node.args[1] if len(node.args) > 1 else None
                        if isinstance(first, ast.Constant) and isinstance(first.value, str):
                            name = first.value.rsplit(".", 1)[-1]
                        elif isinstance(attr, ast.Constant) and isinstance(attr.value, str):
                            name = attr.value
                        else:
                            self.dynamic = True
                if name is not None:
                    self.writes.setdefault(name, []).append(node)

        def scope(self, func):
            if func is None:
                return self.module
            if func not in self.scopes:
                scope = self.scopes[func] = _PytestScope(self.path, func.body, self.module)
                for name in _pytest_arguments(func, False, required=False):
                    scope.bindings.setdefault(name, []).append(_PYTEST_UNKNOWN)
            return self.scopes[func]

        def context(self, node):
            while node.parent is not self.tree:
                parent = node.parent
                if isinstance(parent, ast.FunctionDef) and parent in self.tree.body and node in parent.body:
                    return True, parent
                if isinstance(parent, (ast.ClassDef, *_PYTEST_FUNCTION, ast.Lambda,
                                       ast.ListComp, ast.SetComp, ast.DictComp, ast.GeneratorExp)):
                    return False, None
                node = parent
            return True, None

        def offset(self, node):
            if isinstance(node, ast.Attribute):
                return self.lines[node.end_lineno - 1] + node.end_col_offset - len(node.attr)
            return self.lines[node.lineno - 1] + node.col_offset

        def at(self, offset):
            return published.get(by_location.get((compare_path(self.path), offset)))

        def declaration(self, stmt):
            header = re.compile(r"(?:class|def)[ \t]+(" + re.escape(stmt.name) + r")\b")
            match = header.match(self.text, self.offset(stmt))
            return self.at(match.start(1)) if match else None

        def binding(self, func, node, before):
            if node.id in self.rebound:
                return None, None
            owner, binding = self.scope(func).binding(node.id)
            stmt = binding[0] if isinstance(binding, tuple) else binding
            limit = func.lineno if func is not None and owner is self.module else before
            return (owner, binding) if getattr(stmt, "lineno", limit) < limit else (None, None)

        def construction(self, func, node, before, factory=True):
            # shortcut: one local assignment and one factory return, until wider flows are proven.
            if isinstance(node, ast.Name):
                owner, bound = self.binding(func, node, before)
                if owner is not self.scope(func) or not isinstance(bound, tuple):
                    return None
                stmt, node = bound
                if not isinstance(stmt, ast.Assign) or len(stmt.targets) != 1:
                    return None
                before = stmt.lineno
            if not isinstance(node, ast.Call):
                return None
            callee = node.func
            primary = callee.value if isinstance(callee, ast.Attribute) else callee
            if not isinstance(primary, ast.Name):
                return None
            owner, bound = self.binding(func, primary, before)
            target = self.calls.get(self.offset(callee))
            if target is not None:
                if isinstance(bound, tuple) and isinstance(bound[0], (ast.Import, ast.ImportFrom)):
                    imported = ".".join(bound[1])
                    if isinstance(callee, ast.Attribute):
                        imported += "." + callee.attr
                    if imported == target["qualifiedName"]:
                        return target
                elif isinstance(callee, ast.Name) and isinstance(bound, ast.ClassDef) and self.declaration(bound) == target:
                    return target
            if (not factory or not isinstance(callee, ast.Name) or owner is not self.module
                    or not isinstance(bound, ast.FunctionDef) or bound.decorator_list
                    or not isinstance(bound.body[-1], ast.Return) or bound.name in self.writes):
                return None
            exits = [item for _, item in _pytest_nodes(bound.body)
                     if isinstance(item, (ast.Return, ast.Yield, ast.YieldFrom))]
            if exits == [bound.body[-1]]:
                return self.construction(bound, exits[0].value, exits[0].lineno, factory=False)
            return None

        def argument_class(self, func, receiver):
            # Only direct calls in the indexed module, not a closed-world runtime guarantee.
            if func is None or not func.name.startswith("_") or func.decorator_list or receiver in self.rebound:
                return None
            anchor = self.declaration(func)
            if (anchor is None or anchor["id"] in foreign or func.name in self.writes
                    or self.module.binding(func.name)[1] is not func
                    or self.scope(func).bindings.get(receiver) != [_PYTEST_UNKNOWN]):
                return None
            positional = [arg.arg for arg in (*func.args.posonlyargs, *func.args.args)]
            index = positional.index(receiver) if receiver in positional else len(positional)
            if index == len(positional) and all(arg.arg != receiver for arg in func.args.kwonlyargs):
                return None
            result = None
            for use in self.loads.get(func.name, ()):
                call = use.parent
                allowed, caller = self.context(use)
                if (not allowed or not isinstance(call, ast.Call) or call.func is not use
                        or self.binding(caller, use, call.lineno) != (self.module, func)
                        or any(isinstance(arg, ast.Starred) for arg in call.args)
                        or any(arg.arg is None for arg in call.keywords)):
                    return None
                values = [arg.value for arg in call.keywords
                          if arg.arg == receiver and index >= len(func.args.posonlyargs)]
                if index < len(positional) and index < len(call.args):
                    values.append(call.args[index])
                if len(values) != 1:
                    return None
                target = self.construction(caller, values[0], call.lineno)
                if target is None or result is not None and result != target:
                    return None
                result = target
            return result

        def member(self, target, name, consumer):
            if (self.dynamic or self.path.suffix != ".py" or self.path != self.path.resolve()
                    or target["name"] in self.rebound):
                return None
            _, klass = self.module.binding(target["name"])
            if (not isinstance(klass, ast.ClassDef) or klass.decorator_list or klass.bases or klass.keywords
                    or self.declaration(klass) != target):
                return None
            bindings = _pytest_bindings(klass.body)
            custom = {"__new__", "__getattr__", "__getattribute__", "__setattr__", "__delattr__",
                      "__class__", "__dict__", "__bases__", "__slots__"}
            mutated = custom | {target["name"], "__init__"}
            if (custom.intersection(bindings) or mutated.intersection(self.writes)
                    or self is not consumer and (mutated | {name}).intersection(consumer.writes)):
                return None
            definitions, writes = bindings.get(name, ()), self.writes.get(name, ())
            initializers = bindings.get("__init__", ())
            if initializers and (len(initializers) != 1 or not isinstance(initializers[0], ast.FunctionDef)
                                 or initializers[0] not in klass.body or initializers[0].decorator_list):
                return None
            if not writes and len(definitions) == 1 and isinstance(definitions[0], ast.FunctionDef):
                method = definitions[0]
                member = self.declaration(method) if method in klass.body and not method.decorator_list else None
                kinds = {"method"}
            elif not definitions and len(writes) == 1 and initializers:
                init, field = initializers[0], writes[0]
                positional = init.args.posonlyargs or init.args.args
                stmt = field.parent
                if not (positional and isinstance(field, ast.Attribute) and isinstance(field.ctx, ast.Store)
                        and isinstance(field.value, ast.Name) and field.value.id == positional[0].arg
                        and isinstance(stmt, ast.Assign) and stmt in init.body and stmt.targets == [field]):
                    return None
                if positional[0].arg in _pytest_bindings(init.body):
                    return None
                offset = self.offset(field)
                member = self.at(offset) if self.text.startswith(name, offset) else None
                kinds = {"variable", "constant"}
            else:
                return None
            if member and member["kind"] in kinds and member["qualifiedName"] == target["qualifiedName"] + "." + name:
                return member
            return None

    sources = {}
    for relative, rows in missing.items():
        if relative not in sources:
            sources[relative] = Source(relative)
        consumer = sources[relative]
        if consumer.dynamic:
            continue
        arguments = {}
        for node in ast.walk(consumer.tree):
            if not (isinstance(node, ast.Attribute) and isinstance(node.ctx, ast.Load)
                    and isinstance(node.value, ast.Name)):
                continue
            row = rows.get(consumer.offset(node))
            if row is None or row["requestedSymbol"] != node.attr:
                continue
            allowed, func = consumer.context(node)
            if not allowed:
                continue
            target = consumer.construction(func, node.value, node.lineno)
            if target is None:
                key = (func, node.value.id)
                if key not in arguments:
                    arguments[key] = consumer.argument_class(*key)
                target = arguments[key]
            if target is None:
                continue
            provider = target["file"]
            if provider not in sources:
                sources[provider] = Source(provider)
            member = sources[provider].member(target, node.attr, consumer)
            if member is not None:
                row["reason"] = "LOCAL_CONSTRUCTION_DEFINITION"
                row["detail"] = (f"{member['file']}:{member['startLine']}:{member['startColumn'] + 1} "
                                 f"{member['qualifiedName']}")


_PYTEST_FUNCTION = (ast.FunctionDef, ast.AsyncFunctionDef)
_PYTEST_DECORATORS = {("pytest", "fixture"), ("pytest", "yield_fixture"),
                      ("_pytest", "fixtures", "fixture"), ("_pytest", "fixtures", "yield_fixture")}
_PYTEST_BUILTINS = {
    "tmp_path": ("tmpdir", ("pathlib", "Path", ())),
    "tmp_path_factory": ("tmpdir", ("pytest", "TempPathFactory", ())),
    "monkeypatch": ("monkeypatch", ("pytest", "MonkeyPatch", ())),
    "caplog": ("logging", ("pytest", "LogCaptureFixture", ())),
    **{name: ("capture", ("pytest", "CaptureFixture", (("builtins", element, ()),)))
       for name, element in (("capsys", "str"), ("capfd", "str"), ("capteesys", "str"),
                             ("capsysbinary", "bytes"), ("capfdbinary", "bytes"))},
}
_PYTEST_OBJECT = ("builtins", "object", ())
_PYTEST_UNKNOWN = object()


def _pytest_nodes(body, descend=False):
    stack = [(None, node) for node in reversed(body)]
    while stack:
        parent, node = stack.pop()
        yield parent, node
        if descend or not isinstance(node, (*_PYTEST_FUNCTION, ast.ClassDef, ast.Lambda)):
            stack.extend((node, child) for child in reversed(list(ast.iter_child_nodes(node))))


def _pytest_bindings(body):
    bindings = {}
    for parent, node in _pytest_nodes(body):
        if isinstance(node, (*_PYTEST_FUNCTION, ast.ClassDef)):
            entries = [(node.name, node)]
        elif isinstance(node, (ast.Import, ast.ImportFrom)):
            entries = []
            for name in node.names:
                if isinstance(node, ast.ImportFrom):
                    target = (("." * node.level + (node.module or "")), name.name)
                else:
                    target = (name.name if name.asname else name.name.split(".")[0],)
                entries.append((name.asname or target[-1], (node, target)))
        elif isinstance(node, ast.Name) and isinstance(node.ctx, (ast.Store, ast.Del)):
            if isinstance(parent, ast.comprehension):
                continue
            value = (parent.value if isinstance(parent, (ast.Assign, ast.AnnAssign, ast.NamedExpr))
                     and (not isinstance(parent, ast.Assign) or node in parent.targets) else None)
            entries = [(node.id, (parent, value))]
        elif isinstance(node, CAPTURE_BINDINGS):
            entries = [(getattr(node, "name", None) or getattr(node, "rest", None), _PYTEST_UNKNOWN)]
        else:
            continue
        for name, value in entries:
            bindings.setdefault(name, []).append(value)
    return bindings


class _PytestScope:
    def __init__(self, path, body, outer=None):
        self.path, self.body, self.outer = path, body, outer
        self.bindings = _pytest_bindings(body)

    def binding(self, name):
        if name in self.bindings:
            values = self.bindings[name]
            if len(values) == 1:
                value = values[0]
                stmt = value[0] if isinstance(value, tuple) else value
                if stmt in self.body:
                    return self, value
            return self, _PYTEST_UNKNOWN
        return self.outer.binding(name) if self.outer is not None else (self, None)

    def expression(self, node, before=float("inf"), seen=()):
        """Resolve plain aliases and import paths without running a decorator."""
        if isinstance(node, ast.Name):
            scope, value = self.binding(node.id)
            key = (scope, node.id)
            if isinstance(value, tuple) and value[0].lineno < before and key not in seen:
                stmt, target = value
                if isinstance(stmt, ast.ImportFrom) and stmt.level:
                    return scope, target, None
                if isinstance(target, tuple):
                    return scope, tuple(part for word in target for part in word.split(".")), None
                return scope.expression(target, stmt.lineno, (*seen, key))
            if isinstance(value, (*_PYTEST_FUNCTION, ast.ClassDef)) and value.lineno < before:
                return scope, (node.id,), value
            if value is None and node.id in {"str", "bytes", "int", "float", "bool", "dict",
                                             "tuple", "list", "set", "object", "exec", "eval",
                                             "globals", "locals", "setattr", "delattr"}:
                return scope, ("builtins", node.id), None
        elif isinstance(node, ast.Attribute):
            scope, parts, value = self.expression(node.value, before, seen)
            if parts and value is None:
                return scope, (*parts, node.attr), None
        elif isinstance(node, ast.Call):
            scope, parts, value = self.expression(node.func, before, seen)
            if parts and value is None:
                return scope, parts, node
        return self, (), None


def _pytest_names(node):
    if isinstance(node, ast.Constant) and isinstance(node.value, str):
        return {word.strip() for word in node.value.split(",")} - {""}
    if isinstance(node, (ast.List, ast.Tuple)) and all(
            isinstance(item, ast.Constant) and isinstance(item.value, str) for item in node.elts):
        return {item.value for item in node.elts}
    return None


def _pytest_parametrize(call):
    if not isinstance(call, ast.Call) or any(isinstance(arg, ast.Starred) for arg in call.args):
        return None
    keywords = {kw.arg: kw.value for kw in call.keywords}
    if None in keywords:
        return None
    names = _pytest_names(call.args[0] if call.args else keywords.get("argnames"))
    indirect = call.args[2] if len(call.args) > 2 else keywords.get("indirect", ast.Constant(False))
    if names is None:
        return None
    if isinstance(indirect, ast.Constant) and isinstance(indirect.value, bool):
        return set() if indirect.value else names
    indirect = _pytest_names(indirect)
    return names - indirect if indirect is not None and indirect <= names else None


def _pytest_marks(scope, decorators, before):
    direct = set()
    for decorator in decorators:
        _, parts, call = scope.expression(decorator, before)
        if parts == ("pytest", "mark", "parametrize"):
            names = _pytest_parametrize(call)
            if names is None:
                return None
            direct.update(names)
        elif len(parts) != 3 or parts[:2] != ("pytest", "mark"):
            return None
    return direct


def _pytest_module_marks(scope):
    values = scope.bindings.get("pytestmark")
    if values is None:
        return set()
    _, binding = scope.binding("pytestmark")
    if not isinstance(binding, tuple) or not isinstance(binding[0], (ast.Assign, ast.AnnAssign)):
        return None
    stmt, value = binding
    return _pytest_marks(scope, value.elts if isinstance(value, (ast.List, ast.Tuple)) else [value],
                         stmt.lineno)


def _pytest_fixture(scope, func):
    marks = [scope.expression(decorator, func.lineno) for decorator in func.decorator_list]
    fixtures = [call for _, parts, call in marks if parts in _PYTEST_DECORATORS]
    if not fixtures:
        return False, None, False
    call = fixtures[0]
    if call is None:
        return True, None, len(marks) == 1
    if not isinstance(call, ast.Call) or call.args or any(kw.arg is None for kw in call.keywords):
        return True, _PYTEST_UNKNOWN, False
    name = next((kw.value for kw in call.keywords if kw.arg == "name"), ast.Constant(None))
    if not isinstance(name, ast.Constant) or not (name.value is None or isinstance(name.value, str)):
        return True, _PYTEST_UNKNOWN, False
    return True, name.value or None, len(marks) == 1


def _pytest_dynamic(scope):
    names = scope.bindings
    if any(name in names for name in ("*", "__getattr__", "pytest_plugins", "pytest_configure",
                                      "pytest_fixture_setup", "pytest_pyfunc_call", "pytest_generate_tests",
                                      "pytest_sessionstart", "pytest_runtest_setup", "pytest_addoption",
                                      "pytest_load_initial_conftests", "pytest_cmdline_parse")):
        return True
    if any(name and name.startswith(("pytest_collect", "pytest_pycollect")) for name in names):
        return True
    for _, node in _pytest_nodes(scope.body):
        if isinstance(node, ast.Call):
            _, parts, _ = scope.expression(node.func)
            if (parts in _PYTEST_DECORATORS and node.args
                    or parts in {("builtins", "exec"), ("builtins", "eval"),
                                 ("builtins", "globals"), ("builtins", "locals")}):
                return True
            if parts in {("builtins", "setattr"), ("builtins", "delattr")} and node.args:
                _, target, _ = scope.expression(node.args[0])
                if target[:1] in {("pytest",), ("_pytest",)}:
                    return True
        if isinstance(node, ast.Name) and isinstance(node.ctx, ast.Load) and node.id == "pytestmark":
            return True
        if isinstance(node, ast.Attribute) and isinstance(node.ctx, (ast.Store, ast.Del)):
            _, parts, _ = scope.expression(node)
            if (parts[:1] in {("pytest",), ("_pytest",)} or node.attr in {
                    "pytestmark", "__test__", "__signature__", "__wrapped__", "__defaults__",
                    "__kwdefaults__", "_fixture_function_marker"}):
                return True
    return False


def _pytest_read_tree(path):
    try:
        if path.is_file():
            return ast.parse(path.read_bytes(), filename=str(path))
    except (SyntaxError, ValueError, OSError):
        pass
    return None


def _pytest_builtin_types(site):
    public = _pytest_read_tree(site / "pytest" / "__init__.py")
    if public is None:
        return {}
    exports = _PytestScope(site / "pytest" / "__init__.py", public.body)
    providers = {}
    result = {}
    for name, (module, spec) in _PYTEST_BUILTINS.items():
        if module not in providers:
            path = site / "_pytest" / (module + ".py")
            tree = _pytest_read_tree(path)
            providers[module] = _PytestScope(path, tree.body) if tree is not None else None
        provider = providers[module]
        if provider is None:
            continue
        _, function = provider.binding(name)
        if not isinstance(function, ast.FunctionDef) or _pytest_fixture(provider, function) != (True, None, True):
            continue
        _, exported, _ = exports.expression(ast.Name(id=spec[1]))
        _, provided, declaration = provider.expression(ast.Name(id=spec[1]))
        if spec[0] == "pytest":
            if exported != ("_pytest", module, spec[1]) or not isinstance(declaration, ast.ClassDef):
                continue
        elif provided != ("pathlib", "Path"):
            continue
        annotation = function.returns
        if isinstance(annotation, ast.Subscript):
            _, wrapper, _ = provider.expression(annotation.value)
            if wrapper not in {("typing", "Generator"), ("collections", "abc", "Generator")}:
                continue
            annotation = annotation.slice.elts[0] if isinstance(annotation.slice, ast.Tuple) else annotation.slice
        expected = spec[1] + (f"[{spec[2][0][1]}]" if spec[2] else "")
        if annotation is not None and ast.unparse(annotation) == expected:
            result[name] = spec
    return result


def _pytest_plugin_registration(tree):
    # A store_true option with no enabled default is off in the modeled CLI.
    disabled = set()
    for node in ast.walk(tree):
        if (isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute)
                and node.func.attr == "addoption" and node.args and isinstance(node.args[0], ast.Constant)
                and isinstance(node.args[0].value, str)):
            kwargs = {kw.arg: kw.value for kw in node.keywords}
            action, default = kwargs.get("action"), kwargs.get("default", ast.Constant(False))
            if (None not in kwargs and isinstance(action, ast.Constant) and action.value == "store_true"
                    and isinstance(default, ast.Constant) and default.value is False):
                disabled.add(node.args[0].value)
    stack = list(tree.body)
    while stack:
        node = stack.pop()
        if isinstance(node, ast.If):
            test = node.test
            if (isinstance(test, ast.Call) and isinstance(test.func, ast.Attribute)
                    and test.func.attr == "getoption" and test.args and isinstance(test.args[0], ast.Constant)
                    and isinstance(test.args[0].value, str) and test.args[0].value in disabled):
                stack.extend(node.orelse)
                continue
        if isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute) and node.func.attr in {
                "_register_fixture", "register", "import_plugin", "consider_module", "parsefactories"}:
            return True
        stack.extend(ast.iter_child_nodes(node))
    return False


def _pytest_plugin_names(site_packages, testinfra=None):
    # Read entry points and source; importing a plugin would run project dependencies.
    from configparser import ConfigParser, Error

    fixtures, parametrized, testinfra_host = set(), set(), False
    if os.environ.get("PYTEST_DISABLE_PLUGIN_AUTOLOAD"):
        return fixtures, parametrized, testinfra_host
    try:
        for site in site_packages:
            for metadata in (*site.glob("*.dist-info/entry_points.txt"), *site.glob("*.egg-info/entry_points.txt")):
                config = ConfigParser(interpolation=None)
                config.read_string(metadata.read_text(encoding="utf-8"))
                entries = config["pytest11"] if config.has_section("pytest11") else {}
                for entry, module in entries.items():
                    if not all(part.isidentifier() for part in module.split(".")):
                        return None
                    base = site.joinpath(*module.split("."))
                    path = base.with_suffix(".py")
                    tree = _pytest_read_tree(path) or _pytest_read_tree(base / "__init__.py")
                    if tree is None or _pytest_plugin_registration(tree):
                        return None
                    scope = _PytestScope(path, tree.body)
                    verified_host = (testinfra is not None and site == testinfra["site"]
                                     and entry in {"testinfra", "pytest11.testinfra"}
                                     and module == "testinfra.plugin"
                                     and re.match(r"pytest[-_.]testinfra-", metadata.parent.name.lower())
                                     and _pytest_testinfra_host(scope))
                    if verified_host:
                        if testinfra_host:
                            return None
                        testinfra_host = True
                    if any(name and (name in {"*", "__getattr__", "pytest_plugins", "pytest_fixture_setup",
                                             "pytest_pyfunc_call", "pytest_sessionstart", "pytest_runtest_setup",
                                             "pytest_cmdline_parse", "pytest_load_initial_conftests"}
                                     or name.startswith(("pytest_collect", "pytest_pycollect")))
                           for name in scope.bindings):
                        return None
                    for hook in ("pytest_generate_tests", "pytest_configure"):
                        if hook in scope.bindings and not isinstance(scope.binding(hook)[1], ast.FunctionDef):
                            return None
                    for stmt in tree.body:
                        if isinstance(stmt, _PYTEST_FUNCTION):
                            marked, name, safe = _pytest_fixture(scope, stmt)
                            if marked:
                                if not safe:
                                    return None
                                if not verified_host or (name or stmt.name) not in {"host", "_testinfra_host"}:
                                    fixtures.add(name or stmt.name)
                            if stmt.name == "pytest_generate_tests":
                                uses = [node for node in ast.walk(stmt) if isinstance(node, ast.Attribute)
                                        and node.attr == "parametrize"]
                                calls = [node for node in ast.walk(stmt) if isinstance(node, ast.Call)
                                         and node.func in uses and isinstance(node.func.value, ast.Name)
                                         and node.func.value.id in {arg.arg for arg in stmt.args.args}]
                                if not calls or len(calls) != len(uses):
                                    return None
                                for call in calls:
                                    direct = _pytest_parametrize(call)
                                    if direct is None:
                                        return None
                                    parametrized.update(direct)
                    # Plugins with aliases or re-exports of fixture functions cannot be
                    # distinguished from ordinary imports without importing them.
                    for name, values in scope.bindings.items():
                        if name in _PYTEST_BUILTINS.keys() | {"host", "_testinfra_host"} and any(
                                isinstance(value, tuple) and (not verified_host or name not in {"host", "_testinfra_host"})
                                for value in values):
                            fixtures.add(name)
    except (Error, OSError, UnicodeError):
        return None
    return fixtures, parametrized, testinfra_host


def _pytest_custom_type(scope, func, imported):
    """Evidence from a declared type, or a bounded local constructor flow."""
    def class_origin(owner, parts, target):
        if target is None:
            owner, name = imported(owner, parts)
            if owner is not None and not _pytest_dynamic(owner):
                owner, target = owner.binding(name)
                parts = (name,)
        if isinstance(target, ast.ClassDef) and owner.outer is None:
            return owner, parts[0], target
        return None

    def annotation(value):
        if isinstance(value, ast.Constant) and isinstance(value.value, str):
            try:
                value = ast.parse(value.value, mode="eval").body
            except SyntaxError:
                return None
        args = ()
        if isinstance(value, ast.Subscript):
            elements = value.slice.elts if isinstance(value.slice, ast.Tuple) else (value.slice,)
            args = tuple(annotation(item) for item in elements)
            if None in args:
                return None
            value = value.value
        origin, parts, target = scope.expression(value)
        klass = class_origin(origin, parts, target)
        if klass is not None:
            return (klass[0].path, klass[1], args)
        if target is None and len(parts) > 1 and not parts[0].startswith("."):
            return (".".join(parts[:-1]), parts[-1], args)
        return None

    def infer(function, depth, enclosing=frozenset()):
        if depth == 0 or isinstance(function, ast.AsyncFunctionDef):
            return None
        nodes = list(_pytest_nodes(function.body))
        yields = [node for _, node in nodes if isinstance(node, (ast.Yield, ast.YieldFrom))]
        if yields and depth < 3:
            return None  # A factory that returns a generator doesn't deliver its first yield.
        if function.returns is not None:
            declared = annotation(function.returns)
            if yields:
                if (declared and declared[0] in {"typing", "collections.abc"}
                        and declared[1] in {"Generator", "Iterator", "Iterable"} and declared[2]):
                    return declared[2][0]
                return None
            return declared
        if yields:
            if len(yields) != 1 or not isinstance(yields[0], ast.Yield):
                return None
            exits = yields
        else:
            if not isinstance(function.body[-1], ast.Return):
                return None
            exits = [node for _, node in nodes if isinstance(node, ast.Return)]
        locals_ = _pytest_bindings(function.body)
        params = _pytest_arguments(function, False, required=False)
        captured = {name for _, child in _pytest_nodes(function.body, descend=True)
                    if isinstance(child, (ast.Global, ast.Nonlocal)) for name in child.names}

        def expression(node, before, steps):
            if steps == 0:
                return None
            if isinstance(node, ast.Call):
                root = node.func
                while isinstance(root, ast.Attribute):
                    root = root.value
                if isinstance(root, ast.Name) and (root.id in locals_ or root.id in params
                                                  or root.id in enclosing or root.id in captured):
                    return None
                klass = class_origin(*(scope.outer or scope).expression(node.func))
                if klass is not None:
                    origin, name, target = klass
                    if (not target.bases and not target.keywords and not any(
                            isinstance(stmt, _PYTEST_FUNCTION) and stmt.name == "__new__"
                            for stmt in target.body) and all(
                                origin.expression(mark, target.lineno)[1] in {
                                    ("dataclasses", "dataclass"), ("typing", "final")}
                                for mark in target.decorator_list)):
                        return (origin.path, name, ())
            if isinstance(node, ast.Tuple):
                args = tuple(expression(item, before, steps - 1) for item in node.elts)
                if any(args) and not any(isinstance(item, ast.Starred) for item in node.elts):
                    return ("builtins", "tuple", tuple(item or _PYTEST_OBJECT for item in args))
            if isinstance(node, ast.Name):
                writes = locals_.get(node.id, ())
                if len(writes) != 1 or node.id in params:
                    return None
                binding = writes[0]
                stmt = binding[0] if isinstance(binding, tuple) else binding
                if stmt not in function.body or stmt.lineno >= before:
                    return None
                if node.id in captured:
                    return None
                if isinstance(stmt, ast.FunctionDef) and not stmt.decorator_list:
                    result = infer(stmt, depth - 1, enclosing | locals_.keys() | params)
                    if result:
                        return ("typing", "Callable", (Ellipsis, result))
                if isinstance(binding, tuple):
                    value = binding[1]
                    if isinstance(value, ast.Dict) and not value.keys:
                        return dictionary(node.id, value, steps - 1)
                    return expression(value, stmt.lineno, steps - 1)
            return None

        def dictionary(name, initializer, steps):
            # shortcut: a fresh dict with witnessed item writes; widen only after
            # proving other read/mutation forms cannot change the value type.
            value = None
            parents = {}
            for parent, child in _pytest_nodes(function.body, descend=True):
                parents[child] = parent
                if not isinstance(child, ast.Name) or child.id != name or not isinstance(child.ctx, ast.Load):
                    continue
                if isinstance(parent, ast.Subscript) and parent.value is child:
                    if isinstance(parent.ctx, ast.Load):
                        continue
                    stmt = parents[parent]
                    if (not isinstance(parent.ctx, ast.Store) or not isinstance(stmt, (ast.Assign, ast.AnnAssign))
                            or isinstance(stmt, ast.Assign) and stmt.targets != [parent]
                            or stmt.lineno <= initializer.lineno):
                        return None
                    item = expression(stmt.value, stmt.lineno, steps)
                    if item is None or (value is not None and item != value):
                        return None
                    value = item
                elif not ((isinstance(parent, (ast.For, ast.comprehension)) and parent.iter is child)
                          or isinstance(parent, ast.Return)
                          or (isinstance(parent, ast.Tuple) and isinstance(parents[parent], ast.Return))):
                    return None
            return ("builtins", "dict", (_PYTEST_OBJECT, value)) if value is not None else None

        types = [expression(exit.value, exit.lineno, 5) for exit in exits]
        return types[0] if all(item == types[0] for item in types) else None

    return infer(func, 3)


def _pytest_arguments(func, method, required=True):
    args = func.args
    positional = args.args[1:] if method else args.args
    if not required:
        return {arg.arg for arg in (*args.posonlyargs, *args.args, *args.kwonlyargs, args.vararg, args.kwarg)
                if arg is not None}
    if method and args.posonlyargs:
        return ()
    end = max(0, len(positional) - len(args.defaults))
    return (*positional[:end], *(arg for arg, default in zip(args.kwonlyargs, args.kw_defaults)
                                if default is None))


def _pytest_configured(directory):
    for name in ("pytest.ini", ".pytest.ini", "pyproject.toml", "pytest.toml", ".pytest.toml",
                 "tox.ini", "setup.cfg"):
        path = directory / name
        try:
            if path.is_file() and re.search(
                    r"""(?m)^\s*['"]?(?:addopts|required_plugins|python_files|python_classes|python_functions|"""
                    r"""collect_imported_tests|confcutdir|usefixtures)['"]?\s*[:=]\s*[^#;\s]""",
                    path.read_text(encoding="utf-8")):
                return False
        except (OSError, UnicodeError):
            return False
    return True


def _pytest_importable_type(spec, consumer, modules, root, iskeyword):
    if spec is Ellipsis:
        return True
    provider, _, args = spec
    if isinstance(provider, pathlib.Path) and provider != consumer:
        module = module_name(root, provider)
        if modules.get(module) != provider or not all(
                name.isidentifier() and not iskeyword(name) for name in module.split(".")):
            return False
    return all(_pytest_importable_type(arg, consumer, modules, root, iskeyword) for arg in args)


def fixture_overlays(root, parsed, site_packages, testinfra=None, host_seeds=None):
    """Return in-memory fixture annotations and their changed original lines (base 1)."""
    from keyword import iskeyword

    if os.environ.get("PYTEST_PLUGINS") or os.environ.get("PYTEST_ADDOPTS"):
        return {}
    site = next((site for site in site_packages if (site / "pytest" / "__init__.py").is_file()), None)
    shadowed = {"pytest", "_pytest", "pathlib", "typing", "builtins"}
    if site is None or any(path.stem in shadowed or path.parent.name in shadowed for path in parsed):
        return {}
    files = [path for path, (_, tree, _) in parsed.items() if tree is not None and path.suffix == ".py"
             and (path.name.startswith("test_") or path.name.endswith("_test.py"))]
    if not files:
        return {}
    plugin_names = _pytest_plugin_names(site_packages, testinfra)
    if plugin_names is None:
        return {}
    plugin_fixtures, plugin_direct, testinfra_host = plugin_names
    builtins = _pytest_builtin_types(site)
    modules = {}
    for path in parsed:
        if path.suffix == ".py":
            name = module_name(root, path)
            modules[name] = path if name not in modules else None
    scopes, registries, config = {}, {}, {}

    def module(path):
        if path not in scopes:
            _, tree, _ = parsed.get(path, (None, None, None))
            scopes[path] = _PytestScope(path, tree.body) if tree is not None else None
        return scopes[path]

    def imported(scope, parts):
        if len(parts) < 2:
            return None, None
        if parts[0].startswith("."):
            package = module_name(root, scope.path).split(".")
            if scope.path.name != "__init__.py":
                package.pop()
            suffix = parts[0].lstrip(".")
            above = len(parts[0]) - len(suffix) - 1
            if above >= len(package):
                return None, None
            parts = (*package[:len(package) - above], *((suffix,) if suffix else ()), *parts[1:])
        path = modules.get(".".join(parts[:-1]))
        return (module(path) if path is not None else None), parts[-1]

    def fixture(scope, name, seen):
        key = (scope, name)
        if key in seen:
            return None
        owner, value = scope.binding(name)
        if isinstance(value, _PYTEST_FUNCTION):
            marked, explicit, safe = _pytest_fixture(owner, value)
            return (owner, value, explicit, safe) if marked else None
        if isinstance(value, tuple):
            origin, parts, target = owner.expression(ast.Name(id=name))
            if isinstance(target, _PYTEST_FUNCTION):
                marked, explicit, safe = _pytest_fixture(origin, target)
                return (origin, target, explicit, safe) if marked else None
            if target is None:
                other, attr = imported(origin, parts)
                if other is not None and not _pytest_dynamic(other):
                    return fixture(other, attr, (*seen, key))
        return None

    def registry(scope):
        if scope in registries:
            return registries[scope]
        result = {}
        for bound, values in scope.bindings.items():
            row = fixture(scope, bound, ())
            if row:
                owner, func, explicit, safe = row
                if explicit is _PYTEST_UNKNOWN:
                    registries[scope] = None
                    return None
                name = explicit or bound
                definition = (owner, func) if safe else None
                result[name] = definition if name not in result or result[name] == definition else None
            else:
                if any(isinstance(value, tuple) and (
                        isinstance(value[1], tuple) or isinstance(value[1], (ast.Name, ast.Call, ast.Attribute)))
                       for value in values):
                    result.setdefault(bound, None)
                for item in values:
                    if isinstance(item, _PYTEST_FUNCTION):
                        marked, explicit, _ = _pytest_fixture(scope, item)
                        if marked:
                            if explicit is _PYTEST_UNKNOWN:
                                registries[scope] = None
                                return None
                            result.setdefault(explicit or bound, None)
                        elif bound in {"host", "_testinfra_host"} and item.decorator_list:
                            result.setdefault(bound, None)
        registries[scope] = result
        return result

    overlays, fixture_types = {}, {}
    for path in files:
        scopes_here, directory, known = [], path.parent, False
        while directory.is_relative_to(root):
            if directory not in config:
                config[directory] = _pytest_configured(directory)
            if not config[directory]:
                break
            conftest = directory / "conftest.py"
            if conftest in parsed or conftest.is_file():
                owner = module(conftest)
                if owner is None or _pytest_dynamic(owner) or (definitions := registry(owner)) is None:
                    break
                scopes_here.append(definitions)
            if directory == root:
                known = True
                break
            directory = directory.parent
        if not known:
            continue
        owner = module(path)
        if _pytest_dynamic(owner) or (module_registry := registry(owner)) is None:
            continue
        module_marks = _pytest_module_marks(owner)
        if module_marks is None:
            continue
        text, _, lines = parsed[path]
        annotations = []
        test_contexts = []
        unknown_class = any(name and name.startswith("Test") and any(isinstance(item, tuple) for item in values)
                            for name, values in owner.bindings.items())

        def eligible(scope):
            _, value = scope.binding("__test__")
            return value is None or (isinstance(value, tuple) and isinstance(value[1], ast.Constant)
                                     and value[1].value is True)

        def collect(scope, definitions, inherited):
            inherited = inherited | plugin_direct
            method = scope is not owner
            direct_names = set(inherited)
            uncertain = any(name and name.startswith("test") and any(isinstance(item, tuple) for item in values)
                            for name, values in scope.bindings.items())
            for func in scope.body:
                if not isinstance(func, _PYTEST_FUNCTION) or not func.name.startswith("test"):
                    continue
                if scope.binding(func.name)[1] is not func or _pytest_fixture(scope, func)[0]:
                    continue
                marks = _pytest_marks(scope, func.decorator_list, func.lineno)
                if marks is None:
                    uncertain = True
                    continue
                direct_names.update(marks)
                annotations.append((func, method, definitions, inherited | marks))
            test_contexts.append((scope, definitions, direct_names, uncertain))

        if not eligible(owner):
            continue
        collect(owner, module_registry, module_marks)
        for cls in owner.body:
            if not isinstance(cls, ast.ClassDef) or not cls.name.startswith("Test"):
                continue
            scope = _PytestScope(path, cls.body, owner)
            if not eligible(scope):
                continue
            marks = _pytest_marks(owner, cls.decorator_list, cls.lineno)
            own_marks = _pytest_module_marks(scope)
            if (owner.binding(cls.name)[1] is not cls or cls.bases or cls.keywords or marks is None
                    or own_marks is None or _pytest_dynamic(scope) or "__init__" in scope.bindings
                    or "__new__" in scope.bindings or (definitions := registry(scope)) is None):
                unknown_class = True
                continue
            collect(scope, definitions, module_marks | marks | own_marks)

        for scope, definitions, direct, uncertain in test_contexts:
            if uncertain or scope is owner and (unknown_class or any(other[3] for other in test_contexts)):
                continue
            if scope is owner:
                direct = direct | {name for _, defs, names, _ in test_contexts[1:] for name in defs.keys() | names}
            for definition in set(definitions.values()) - {None}:
                origin, func = definition
                if origin is scope:
                    annotations.append((func, scope is not owner, definitions, direct))

        insertions = []
        for func, method, own, direct in annotations:
            writes = _pytest_bindings(func.body)
            captured = {name for _, stmt in _pytest_nodes(func.body, descend=True)
                        if isinstance(stmt, (ast.Global, ast.Nonlocal)) for name in stmt.names}
            for arg in _pytest_arguments(func, method):
                name = arg.arg
                if name in direct or name in writes or name in captured:
                    continue
                spec = None
                for definitions in (own, module_registry, *scopes_here):
                    if name in definitions:
                        definition = definitions[name]
                        if arg.annotation is None and definition is not None and definition[1] is not func:
                            if definition not in fixture_types:
                                fixture_types[definition] = _pytest_custom_type(*definition, imported)
                            spec = fixture_types[definition]
                        break
                else:
                    if name not in plugin_fixtures:
                        if name == "host" and testinfra_host and host_seeds is not None:
                            private = "_testinfra_host"
                            if (private not in direct and private not in plugin_fixtures
                                    and not any(private in registry for registry in
                                                (own, module_registry, *scopes_here))):
                                host_seeds.add(arg)
                        if arg.annotation is None:
                            spec = builtins.get(name)
                if (spec is not None and spec[:2] != ("testinfra.host", "Host")
                        and _pytest_importable_type(spec, path, modules, root, iskeyword)):
                    insertions.append((arg.lineno, lines[arg.lineno - 1] + arg.end_col_offset, spec))
        if not insertions:
            continue
        taken = set(re.findall(r"\w+", normalize("NFKC", text)))
        aliases, imports = {}, []

        def render(spec):
            if spec is Ellipsis:
                return "..."
            provider, name, args = spec
            key = (provider, name)
            if key not in aliases:
                index = len(aliases)
                alias = f"_KivgraphPytest{index}"
                while alias in taken:
                    index += 1
                    alias = f"_KivgraphPytest{index}"
                taken.add(alias)
                aliases[key] = alias
                if provider == path:
                    imports.append(f"{alias} = {name}")
                else:
                    if isinstance(provider, pathlib.Path):
                        provider = module_name(root, provider)
                    imports.append(f"from {provider} import {name} as {alias}")
            suffix = "[" + ", ".join(map(render, args)) + "]" if args else ""
            return aliases[key] + suffix

        chunks, previous = [], 0
        for line, offset, spec in sorted(insertions, key=lambda row: row[1]):
            chunks.extend((text[previous:offset], ": " + render(spec)))
            previous = offset
        chunks.extend((text[previous:], "\n\n", "\n".join(imports), "\n"))
        overlays[path] = ("".join(chunks), {line for line, _, _ in insertions})
    return overlays


_TI_HOST = ("testinfra", "host", "Host")
_TI_RESULT = ("testinfra", "backend", "base", "CommandResult")
_TI_STR = ("builtins", "str")
_TI_INT = ("builtins", "int")
_TI_FACTORIES = {("testinfra", "get_host"), ("testinfra", "host", "get_host"), (*_TI_HOST, "get_host")}
_TI_METHODS = {"run": _TI_RESULT, "check_output": _TI_STR}
_TI_PROPERTIES = {"stdout": _TI_STR, "stderr": _TI_STR, "rc": _TI_INT}
_TI_STR_METHODS = {
    **dict.fromkeys(("strip", "lstrip", "rstrip", "lower", "upper", "removeprefix", "removesuffix"), _TI_STR),
    **dict.fromkeys(("split", "rsplit", "splitlines"), ("list", _TI_STR)),
    **dict.fromkeys(("partition", "rpartition"), ("tuple", (_TI_STR,) * 3)),
    **dict.fromkeys(("startswith", "endswith", "count"), None),
}
_TI_MEMBERS = _TI_METHODS.keys() | _TI_PROPERTIES.keys() | _TI_STR_METHODS.keys() | {"Host", "get_host"}


def _testinfra_scope(path, body, outer=None):
    scope = _PytestScope(path, body, outer)
    entries = scope.bindings.get("testinfra", ())
    # `import testinfra` and `import testinfra.host` bind the same package.
    if len(entries) > 1 and all(isinstance(item, tuple) and isinstance(item[0], ast.Import)
                                and item[1] == ("testinfra",) and item[0] in body for item in entries):
        scope.bindings["testinfra"] = [entries[0]]
    return scope


def _pytest_testinfra_host(scope):
    # The public fixture is a pass-through. The private fixture receives only
    # the installed hook's indirect get_hosts parametrization.
    scope = _testinfra_scope(scope.path, scope.body)
    host, private, generate = (scope.binding(name)[1] for name in
                               ("host", "_testinfra_host", "pytest_generate_tests"))
    if not all(isinstance(func, ast.FunctionDef) for func in (host, private, generate)):
        return False
    for func, arg in ((host, "_testinfra_host"), (private, "request")):
        if (_pytest_fixture(scope, func) != (True, None, True)
                or [item.arg for item in _pytest_arguments(func, False)] != [arg]
                or scope.expression(func.returns)[1] != _TI_HOST
                or len(func.body) != 1 or not isinstance(func.body[0], ast.Return)):
            return False
    value, cast = host.body[0].value, private.body[0].value
    if (not isinstance(value, ast.Name) or value.id != "_testinfra_host" or not isinstance(cast, ast.Call)
            or scope.expression(cast.func)[1] != ("typing", "cast") or len(cast.args) != 2 or cast.keywords
            or scope.expression(cast.args[0])[1] != _TI_HOST or ast.unparse(cast.args[1]) != "request.param"):
        return False
    local = _pytest_bindings(generate.body)
    if "testinfra" in local or "testinfra" in _pytest_arguments(generate, False, required=False):
        return False
    calls = [node for _, node in _pytest_nodes(generate.body) if isinstance(node, ast.Call)]
    factory = [call for call in calls if scope.expression(call.func)[1] == ("testinfra", "get_hosts")]
    params = [call for call in calls if isinstance(call.func, ast.Attribute) and call.func.attr == "parametrize"]
    if len(factory) != 1 or len(params) != 1 or len(params[0].args) != 2 or _pytest_parametrize(params[0]) != set():
        return False
    name, values = params[0].args
    if not (isinstance(name, ast.Constant) and name.value == "_testinfra_host" and isinstance(values, ast.Name)):
        return False
    writes = local.get(values.id, ())
    return (len(writes) in {1, 2} and all(isinstance(write, tuple) for write in writes)
            and writes[0][1] is factory[0] and (len(writes) == 1 or (
                isinstance(writes[1][1], ast.Call) and isinstance(writes[1][1].func, ast.Name)
                and writes[1][1].func.id == "sorted" and values.id != "sorted"
                and "sorted" not in scope.bindings and "sorted" not in local
                and writes[1][1].args
                and ast.unparse(writes[1][1].args[0]) == values.id)))


def _testinfra_contract(parsed, site_packages):
    if any(path.stem == "testinfra" or path.parent.name == "testinfra" for path in parsed):
        return None
    for site in site_packages:
        files = {parts: site.joinpath(*parts[:-1]).with_suffix(".py") for parts in (_TI_HOST, _TI_RESULT)}
        init = site / "testinfra" / "__init__.py"
        public = _pytest_read_tree(init)
        if public is None:
            continue
        exports = _PytestScope(init, public.body)
        targets = {}
        for parts, path in files.items():
            tree = _pytest_read_tree(path)
            if tree is None:
                return None
            owner = _testinfra_scope(path, tree.body)
            _, cls = owner.binding(parts[-1])
            if not isinstance(cls, ast.ClassDef):
                return None
            decorators = [owner.expression(mark, cls.lineno)[1:] for mark in cls.decorator_list]
            if decorators and (parts != _TI_RESULT or decorators != [(("dataclasses", "dataclass"), None)]):
                return None
            if parts == _TI_HOST:
                targets[parts, "Host"] = path, cls.lineno
            members = _PytestScope(path, cls.body, owner)
            expected = _TI_METHODS if parts == _TI_HOST else _TI_PROPERTIES
            for name, result in expected.items():
                _, definition = members.binding(name)
                if (not isinstance(definition, ast.FunctionDef)
                        or members.expression(definition.returns)[1] != result
                        or (parts == _TI_RESULT and (len(definition.decorator_list) != 1
                            or not isinstance(definition.decorator_list[0], ast.Name)
                            or definition.decorator_list[0].id != "property" or "property" in owner.bindings))
                        or (parts == _TI_HOST and definition.decorator_list)):
                    return None
                targets[parts, name] = path, definition.lineno
            if parts == _TI_HOST:
                for name in ("get_host", "get_hosts"):
                    _, method = members.binding(name)
                    if (not isinstance(method, ast.FunctionDef) or len(method.decorator_list) != 1
                            or not isinstance(method.decorator_list[0], ast.Name)
                            or method.decorator_list[0].id != "classmethod" or "classmethod" in owner.bindings
                            or exports.expression(ast.Name(id=name))[1] != ("testinfra", "host", name)):
                        return None
                    if name == "get_host":
                        targets[parts, name] = path, method.lineno
                    _, exported = owner.binding(name)
                    if not (isinstance(exported, tuple) and isinstance(exported[1], ast.Attribute)
                            and exported[1].attr == name
                            and owner.expression(exported[1].value, exported[0].lineno)[2] is cls):
                        return None
        return {"site": site, "targets": targets}
    return None


class _TestinfraFlow:
    """Prove a receiver from a fixture or factory, not from its spelling."""

    def __init__(self, root, parsed, seeds):
        self.root = root
        self.scopes, self.modules, self.context = {}, {}, {}
        self.arguments, self.calls, self.escaped = {}, {}, set()
        self.cache, self.seeds = {}, seeds
        self.rebound, self.changed_contract = set(), set()
        for path, (_, tree, _) in parsed.items():
            if tree is None:
                continue
            name = tuple(module_name(root, path).split("."))
            self.modules[name] = self.scope(path, tree, None) if name not in self.modules else None
        for node, scope in self.context.items():
            if not isinstance(node, (ast.Name, ast.Attribute)) or not isinstance(node.ctx, ast.Load):
                continue
            if isinstance(node, ast.Name):
                owner, _ = scope.binding(node.id)
                owner.reads.setdefault(node.id, []).append(node)
            if isinstance(node.parent, ast.Attribute) and node.parent.value is node:
                continue
            target = self.reference(scope, node)
            if isinstance(target, ast.FunctionDef):
                if isinstance(node.parent, ast.Call) and node.parent.func is node:
                    self.calls.setdefault(target, []).append(node.parent)
                else:
                    self.escaped.add(target)

    def scope(self, path, owner, outer):
        scope = self.scopes[owner] = _testinfra_scope(path, owner.body, outer)
        scope.owner = owner
        if "*" in scope.bindings:
            self.rebound.add((scope, "*"))
        scope.args = {}
        scope.reads = {}
        if isinstance(owner, _PYTEST_FUNCTION):
            args = owner.args
            for arg in (*args.posonlyargs, *args.args, *args.kwonlyargs, args.vararg, args.kwarg):
                if arg is not None:
                    scope.args[arg.arg] = arg
                    self.arguments[arg] = owner
                    scope.bindings.setdefault(arg.arg, []).append(_PYTEST_UNKNOWN)
        for _, node in _pytest_nodes(owner.body):
            self.context[node] = scope
            if isinstance(node, (*_PYTEST_FUNCTION, ast.ClassDef)):
                extra = list(node.decorator_list)
                if isinstance(node, _PYTEST_FUNCTION):
                    extra.extend(item for item in (node.returns, node.args) if item is not None)
                for _, child in _pytest_nodes(extra):
                    self.context[child] = scope
                if isinstance(node, ast.ClassDef):
                    for _, child in _pytest_nodes((*node.bases, *node.keywords)):
                        self.context[child] = scope
                self.scope(path, node, outer if isinstance(owner, ast.ClassDef) else scope)
            elif isinstance(node, (ast.Global, ast.Nonlocal)):
                for name in node.names:
                    here = scope
                    while here is not None:
                        self.rebound.add((here, name))
                        here = here.outer
            elif isinstance(node, ast.Attribute) and isinstance(node.ctx, (ast.Store, ast.Del)):
                self.rebound_member(scope, node.value, node.attr)
            elif (isinstance(node, ast.Call) and isinstance(node.func, (ast.Name, ast.Attribute))
                  and (node.func.id if isinstance(node.func, ast.Name) else node.func.attr) in {"setattr", "delattr"}
                  and len(node.args) >= 2 and isinstance(node.args[1], ast.Constant)
                  and isinstance(node.args[1].value, str)):
                self.rebound_member(scope, node.args[0], node.args[1].value)
            elif (isinstance(node, ast.Call) and isinstance(node.func, ast.Name)
                  and node.func.id in {"exec", "eval", "globals", "locals"}):
                self.rebound.add((scope, "*"))
        return scope

    def rebound_member(self, scope, receiver, name):
        self.rebound.add((scope, name))
        if name not in _TI_MEMBERS:
            return
        _, target, declaration = scope.expression(receiver)
        if declaration is None and target in {("testinfra",), ("testinfra", "host"), _TI_HOST, _TI_RESULT}:
            self.changed_contract.add(name)
        if isinstance(receiver, ast.Name):
            self.rebound.add((scope, receiver.id))

    def reference(self, scope, node, depth=3):
        if depth == 0 or self.blocked(scope, "*"):
            return None
        head = node
        while isinstance(head, ast.Attribute):
            head = head.value
        if (isinstance(head, ast.Name) and (self.blocked(scope, head.id)
                or self.comprehension_binding(head) is not None)):
            return None
        owner, parts, declaration = scope.expression(node, getattr(node, "lineno", float("inf")))
        if declaration is not None:
            return declaration
        if not parts:
            return None
        if parts[0].startswith("."):
            package = module_name(self.root, owner.path).split(".")
            if owner.path.name != "__init__.py":
                package.pop()
            suffix = parts[0].lstrip(".")
            above = len(parts[0]) - len(suffix) - 1
            if above >= len(package):
                return None
            parts = (*package[:len(package) - above], *(suffix.split(".") if suffix else ()), *parts[1:])
        if len(parts) > 1 and parts[:-1] in self.modules:
            module = self.modules[parts[:-1]]
            if module is not None and "*" not in module.bindings:
                return self.reference(module, ast.Name(id=parts[-1]), depth - 1)
            return None
        return parts

    def blocked(self, scope, name):
        if name in self.changed_contract:
            return True
        while scope is not None:
            if (scope, name) in self.rebound:
                return True
            scope = scope.outer
        return False

    @staticmethod
    def comprehension_binding(node):
        part = node
        while hasattr(part, "parent"):
            parent = part.parent
            if isinstance(parent, (*_PYTEST_FUNCTION, ast.ClassDef)):
                break
            if isinstance(parent, (ast.ListComp, ast.SetComp, ast.DictComp, ast.GeneratorExp)):
                for generator in parent.generators:
                    if any(isinstance(target, ast.Name) and target.id == node.id for target in ast.walk(generator.target)):
                        if part is generator and generator is parent.generators[0]:
                            break
                        if len(parent.generators) == 1 and isinstance(generator.target, ast.Name):
                            return generator
                        return _PYTEST_UNKNOWN
            part = parent
        return None

    def immutable_record(self, node, cls):
        scope = self.context[cls]
        if (cls.bases or cls.keywords or len(cls.decorator_list) != 1
                or not isinstance(mark := cls.decorator_list[0], ast.Call)
                or self.reference(scope, mark.func) != ("dataclasses", "dataclass")
                or mark.args or len(mark.keywords) != 1 or mark.keywords[0].arg != "frozen"
                or not isinstance(frozen := mark.keywords[0].value, ast.Constant) or frozen.value is not True):
            return None
        fields = []
        for field in cls.body:
            if not isinstance(field, ast.AnnAssign) or field.value is not None or not isinstance(field.target, ast.Name):
                return None
            if isinstance(field.annotation, ast.Subscript) and isinstance(field.annotation.value, ast.Attribute):
                if field.annotation.value.attr in {"ClassVar", "InitVar"}:
                    return None
            if isinstance(field.annotation, ast.Subscript) and isinstance(field.annotation.value, ast.Name):
                if self.reference(scope, field.annotation.value) in {
                        ("typing", "ClassVar"), ("dataclasses", "InitVar")}:
                    return None
            fields.append(field.target.id)
        if len(node.args) > len(fields) or any(isinstance(arg, ast.Starred) for arg in node.args):
            return None
        args = dict(zip(fields, node.args))
        for kw in node.keywords:
            if kw.arg not in fields or kw.arg in args:
                return None
            args[kw.arg] = kw.value
        if len(args) == len(fields):
            return "record", tuple((name, self.value(args[name])) for name in fields)
        return None

    @staticmethod
    def common(values):
        first = next(values, None)
        return first if first is not None and all(item == first for item in values) else None

    @classmethod
    def element(cls, value, index=None):
        if value and value[0] == "list":
            return value[1]
        if value and value[0] == "tuple":
            items = value[1]
            if index is None:
                return cls.common(iter(items))
            if -len(items) <= index < len(items):
                return items[index]
        return None

    def parameter(self, arg):
        func = self.arguments[arg]
        calls = self.calls.get(func)
        if func in self.escaped or (func.decorator_list and arg not in self.seeds):
            return None
        if arg in self.seeds and not calls:
            return _TI_HOST
        positional = [item.arg for item in (*func.args.posonlyargs, *func.args.args)]

        def actual(call):
            if any(isinstance(item, ast.Starred) for item in call.args) or any(kw.arg is None for kw in call.keywords):
                return None
            for kw in call.keywords:
                if kw.arg == arg.arg:
                    return self.value(kw.value)
            if arg.arg in positional and (i := positional.index(arg.arg)) < len(call.args):
                return self.value(call.args[i])
            return None

        value = self.common(actual(call) for call in calls or ())
        return value if arg not in self.seeds or value == _TI_HOST else None

    def assigned(self, node, scope, writes):
        # A conditional-only write (or a later write) cannot initialise a
        # receiver. Additional writes must agree, including writes in loops.
        enclosing = set()
        part = node
        while hasattr(part, "parent") and part is not scope.owner:
            parent = part.parent
            enclosing.update(id(suite) for _, suite in ast.iter_fields(parent)
                             if isinstance(suite, list) and part in suite)
            part = parent
        defined, values = False, []
        for item in writes:
            if not isinstance(item, tuple):
                return None
            stmt, rhs = item
            if not isinstance(stmt, (ast.Assign, ast.AnnAssign, ast.For, ast.Tuple, ast.List)):
                return None
            indexes = []
            while isinstance(stmt, (ast.List, ast.Tuple)):
                if not indexes:
                    matches = [child for child in stmt.elts if isinstance(child, ast.Name) and child.id == node.id]
                    if len(matches) != 1:
                        return None
                    target = matches[0]
                if target not in stmt.elts or any(isinstance(part, ast.Starred) for part in stmt.elts):
                    return None
                indexes.append(stmt.elts.index(target))
                target, stmt = stmt, stmt.parent
            if isinstance(stmt, ast.For):
                value = self.element(self.value(stmt.iter))
                defined |= id(stmt.body) in enclosing
            elif isinstance(stmt, (ast.Assign, ast.AnnAssign)):
                defined |= stmt.lineno < node.lineno and any(
                    isinstance(suite, list) and id(suite) in enclosing and stmt in suite
                    for _, suite in ast.iter_fields(stmt.parent))
                value = self.value(stmt.value if indexes else rhs)
            else:
                return None
            for index in reversed(indexes):
                value = self.element(value, index)
            values.append(value)
        return self.common(iter(values)) if defined else None

    def value(self, node):
        if node is None:
            return None
        if node not in self.cache:
            self.cache[node] = None  # Recursive/ambiguous flows never prove a type.
            self.cache[node] = self.infer(node)
        return self.cache[node]

    def infer(self, node):
        scope = self.context.get(node)
        if scope is None or self.blocked(scope, "*"):
            return None
        if isinstance(node, ast.Constant) and type(node.value) is int:
            return _TI_INT
        if isinstance(node, ast.Name):
            comprehension = self.comprehension_binding(node)
            if comprehension is not None:
                return self.element(self.value(comprehension.iter)) if isinstance(comprehension, ast.comprehension) else None
            owner, _ = scope.binding(node.id)
            if (owner, node.id) in self.rebound:
                return None
            writes = owner.bindings.get(node.id, ())
            arg = owner.args.get(node.id)
            if arg is not None:
                value = self.parameter(arg) if len(writes) == 1 else None
            else:
                value = self.assigned(node, owner, writes)
            if value and value[0] == "list":
                # shortcut: only read-only indexed and iterated list locals; widen
                # after tracking alias and argument mutations across calls.
                for use in owner.reads.get(node.id, ()):
                    parent = use.parent
                    if not ((isinstance(parent, ast.Subscript) and parent.value is use
                             and isinstance(parent.ctx, ast.Load)) or
                            (isinstance(parent, (ast.For, ast.comprehension)) and parent.iter is use)):
                        return None
            return value
        if isinstance(node, ast.Attribute):
            receiver = self.value(node.value)
            if receiver == _TI_RESULT and not self.blocked(scope, node.attr):
                return _TI_PROPERTIES.get(node.attr)
            if receiver and receiver[0] == "record" and not self.blocked(scope, node.attr):
                return next((value for name, value in receiver[1] if name == node.attr), None)
        if isinstance(node, ast.Subscript):
            if self.value(node.slice) == _TI_INT:
                return self.element(self.value(node.value), getattr(node.slice, "value", None))
        if isinstance(node, ast.Tuple) and not any(isinstance(item, ast.Starred) for item in node.elts):
            return "tuple", tuple(self.value(item) for item in node.elts)
        if isinstance(node, ast.List) and not any(isinstance(item, ast.Starred) for item in node.elts):
            return "list", self.common(self.value(item) for item in node.elts)
        if isinstance(node, ast.ListComp):
            return "list", self.value(node.elt)
        if isinstance(node, ast.Call):
            target = self.reference(scope, node.func)
            if isinstance(target, tuple) and target in _TI_FACTORIES and not self.blocked(scope, "get_host"):
                return _TI_HOST
            if isinstance(target, ast.ClassDef):
                return self.immutable_record(node, target)
            if isinstance(target, ast.FunctionDef) and not target.decorator_list and isinstance(target.body[-1], ast.Return):
                exits = []
                for _, child in _pytest_nodes(target.body):
                    if isinstance(child, (ast.Yield, ast.YieldFrom)):
                        return None
                    if isinstance(child, ast.Return):
                        exits.append(child.value)
                return self.common(self.value(value) for value in exits)
            if isinstance(node.func, ast.Attribute) and not self.blocked(scope, node.func.attr):
                receiver, member = self.value(node.func.value), node.func.attr
                if receiver == _TI_HOST:
                    return _TI_METHODS.get(member)
                if receiver == _TI_STR:
                    return _TI_STR_METHODS.get(member)
        return None

    def member(self, node, name):
        scope = self.context.get(node)
        if scope is None:
            return None
        if is_type_position(node):
            annotation = node
            if isinstance(node, ast.Constant):
                try:
                    annotation = ast.parse(node.value, mode="eval").body
                except SyntaxError:
                    return None
                annotation.lineno = node.lineno
            if isinstance(annotation, (ast.Name, ast.Attribute)):
                token = annotation.id if isinstance(annotation, ast.Name) else annotation.attr
                if name == token and self.reference(scope, annotation) == _TI_HOST:
                    return _TI_HOST, "Host"
        if (isinstance(node, (ast.Name, ast.Attribute)) and isinstance(node.parent, ast.Call)
                and node.parent.func is node and self.reference(scope, node) in _TI_FACTORIES
                and not self.blocked(scope, "get_host")):
            return _TI_HOST, "get_host"
        if not isinstance(node, ast.Attribute) or self.blocked(scope, name):
            return None
        receiver = self.value(node.value)
        if ((receiver == _TI_HOST and name in _TI_METHODS)
                or (receiver == _TI_RESULT and name in _TI_PROPERTIES)
                or (receiver == _TI_STR and name in _TI_STR_METHODS)):
            return receiver, name
        return None


def _testinfra_definitions(root, contract, requested, lsp, definitions):
    if not requested:
        return {}
    probe = root / "_kivgraph_testinfra_contract.py"
    while probe.exists():
        probe = probe.with_name("_" + probe.name)
    document = uri(probe)
    header = ("from testinfra.host import Host\n"
              "from testinfra.backend.base import CommandResult\n"
              "def check(host: Host, result: CommandResult, text: str):\n")
    receivers = {_TI_HOST: "host", _TI_RESULT: "result", _TI_STR: "text"}
    lines, sites = [], []
    for key in sorted(requested):
        owner, name = key
        if key not in contract["targets"] and owner != _TI_STR:
            continue
        if name == "Host":
            sites.append((key, 2, header.splitlines()[2].index("Host")))
        else:
            prefix = "    " + ("Host" if name == "get_host" else receivers[owner]) + "."
            sites.append((key, 3 + len(lines), len(prefix)))
            lines.append(prefix + name)
    lsp.notify("textDocument/didOpen", {"textDocument": {"uri": document, "languageId": "python",
               "version": 1, "text": header + "\n".join(lines or ["    pass"]) + "\n"}})
    result = {}
    try:
        for target, line, column in sites:
            locations = [definition_location(item)[:2] for item in
                         definitions(document, {"line": line, "character": column})]
            if target in contract["targets"]:
                path, declaration = contract["targets"][target]
                locations = [(p, key) for p, key in locations if key is not None
                             and key[:2] == (compare_path(path), declaration - 1)]
            else:
                locations = [(p, key) for p, key in locations if key is not None
                             and pathlib.Path(p).name == "builtins.pyi" and any(
                                 "typeshed" in part for part in pathlib.Path(p).parts)]
            if locations and len({key[0] for _, key in locations}) == 1:
                path, (_, line, column) = min(locations, key=lambda item: item[1])
                qualified = ".".join(target[0] if target[1] == "Host" else (*target[0], target[1]))
                result[target] = f"{path}:{line + 1}:{column + 1} {qualified}"
    finally:
        lsp.notify("textDocument/didClose", {"textDocument": {"uri": document}})
    return result


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--root", required=True)
    parser.add_argument("--analyzer", default="pyright-langserver")
    parser.add_argument("--basedpyright-venv-path", default="")
    parser.add_argument("--basedpyright-venv", default="")
    parser.add_argument("--include-tests", action="store_true")
    parser.add_argument("--include-generated", action="store_true")
    parser.add_argument("--include-external", action="store_true")
    args = parser.parse_args()
    root = pathlib.Path(args.root).resolve()
    environment = venv_location(root, args.basedpyright_venv_path, args.basedpyright_venv)
    site_packages = basedpyright_site_packages(environment)
    files = []
    parsed = {}
    byte_offsets = {}
    omitted_bindings = set()
    for path in source_files(root, environment):
        relative_parts = path.relative_to(root).parts
        if any(part in {".git", ".venv", "venv", "__pycache__", ".tox"} for part in relative_parts):
            continue
        if not args.include_tests and is_test_path("/".join(relative_parts)):
            continue
        if not args.include_generated and any(part in {"build", "dist"} or part.endswith(("_generated.py", ".generated.py")) for part in relative_parts):
            continue
        # CRLF must keep both bytes; lone CR can become LF without moving offsets.
        with path.open(encoding="utf-8", errors="replace", newline="") as source:
            text = re.sub(r"\r(?!\n)", "\n", source.read())
        lines = starts(text)
        try:
            tree = ast.parse(text, filename=str(path))
            if not text.isascii():
                offsets = byte_offsets[path.relative_to(root).as_posix()] = unicode_offsets(text)
                # AST columns count UTF-8 bytes; the resolver indexes Python strings.
                for node in ast.walk(tree):
                    if hasattr(node, "lineno"):
                        for line, field in ((node.lineno, "col_offset"), (node.end_lineno, "end_col_offset")):
                            if line is not None:
                                base = lines[line - 1]
                                index = bisect_left(offsets, offsets[base] + getattr(node, field), lo=base)
                                setattr(node, field, index - base)
            record_local_bindings(tree, text, lines, compare_path(path), omitted_bindings)
        except SyntaxError:
            tree = None
        files.append(path)
        parsed[path] = (text, tree, lines)

    # Keyed by the comparison spelling, because the only reader that looks a
    # path up here is holding one the language server chose rather than one
    # this walk produced.
    contents = {compare_path(path): text for path, (text, _, _) in parsed.items()}
    lsp = LSP(args.analyzer, root, environment, site_packages)
    try:
        for path, (text, _, _) in parsed.items():
            lsp.notify("textDocument/didOpen", {"textDocument":
                {"uri": uri(path), "languageId": "python", "version": 1, "text": text}})

        symbols = []
        by_location = {}
        runtime_anchors = {}
        for path in files:
            path_key = compare_path(path)
            text = contents[path_key]
            guard_import_line, runtime_bindings = runtime_class_bindings(parsed[path][1]) if lsp.supports_references else (0, {})
            rows = lsp.request("textDocument/documentSymbol", {"textDocument": {"uri": uri(path)}}) or []
            relative = path.relative_to(root).as_posix()

            module = module_name(root, path)
            module_id = f"{relative}\x00{module}\x00module"
            module_symbol = {"id": module_id, "file": relative,
                             "name": module.split(".")[-1],
                             "qualifiedName": module, "kind": "module",
                             "exported": True, "signature": f"module {module}",
                             "startLine": 1, "startColumn": 0, "start": 0,
                             "endLine": text.count("\n") + 1,
                             "endColumn": utf16_column(text, len(text)), "end": len(text)}
            symbols.append(module_symbol)
            by_location[(path_key, 0)] = module_id

            # A class body owns members even when declared inside a callable.
            # Pyright lists instance fields there too; variables under methods
            # are still locals, not graph targets.
            def visit(entries, prefix="", inside_callable=False):
                for row in entries:
                    name = row.get("name", "").strip()
                    if not name:
                        continue
                    kind = symbol_kind(row.get("kind", 0))
                    omit = inside_callable and kind in {"variable", "constant", "type_parameter"}
                    symbol_range = row.get("range", row.get("location", {}).get("range", {}))
                    selection = row.get("selectionRange", symbol_range)
                    start = offset_at(text, selection.get("start", {}).get("line", 0), selection.get("start", {}).get("character", 0))
                    if omit:
                        omitted_bindings.add((path_key, start))
                        continue
                    qualified = f"{prefix}.{name}" if prefix else f"{module}.{name}"
                    span = symbol_range or selection
                    end = offset_at(text, span.get("end", {}).get("line", 0), span.get("end", {}).get("character", 0))
                    symbol_id = f"{relative}\x00{qualified}\x00{kind}"
                    symbol = {"id": symbol_id, "file": relative, "name": name,
                              "qualifiedName": qualified, "kind": kind,
                              "exported": not name.startswith("_"),
                              "signature": f"{kind} {qualified}"}
                    symbol.update({"startLine": text.count("\n", 0, start) + 1,
                                  "startColumn": utf16_column(text, start), "start": start,
                                  "endLine": text.count("\n", 0, end) + 1,
                                  "endColumn": utf16_column(text, end), "end": end})
                    symbols.append(symbol)
                    by_location[(path_key, start)] = symbol_id
                    declaration = runtime_bindings.get(name) if not prefix and kind == "class" else None
                    if (declaration is not None and "selectionRange" in row
                            and selection["start"]["line"] == declaration.lineno - 1):
                        runtime_anchors.setdefault(path, {})[name] = (symbol_id, selection, guard_import_line)
                    visit(row.get("children", []), qualified,
                          kind in {"function", "method", "constructor", "property"}
                          or (inside_callable and kind != "class"))
            visit(rows)

        function_symbol_ids = {row["id"] for row in symbols
                               if row["kind"] in {"function", "method", "constructor"}}

        def target_at(path, offset):
            try:
                relative = pathlib.Path(path).resolve().relative_to(root).as_posix()
            except ValueError:
                return ""
            candidates = [row for row in symbols
                          if row["file"] == relative
                          and row["start"] <= offset <= row["end"]]
            if not candidates:
                return ""
            candidates.sort(key=lambda row: (row["end"] - row["start"], row["qualifiedName"]))
            return candidates[0]["id"]

        def definitions(document_uri, position):
            result = lsp.request("textDocument/definition", {
                "textDocument": {"uri": document_uri}, "position": position})
            return result if isinstance(result, list) else ([result] if result else [])

        unindexed_paths = {}

        def unindexed_reason(key):
            if key in omitted_bindings:
                return "LOCAL_BINDING_NOT_INDEXED"
            target_file = key[0]
            if target_file in contents:
                return "LOCAL_TARGET_NOT_INDEXED"
            if target_file not in unindexed_paths:
                target = pathlib.Path(target_file).resolve()
                external = not target.is_relative_to(root) or in_environment(target, site_packages)
                unindexed_paths[target_file] = "EXTERNAL_DEFINITION" if external else "TARGET_NOT_INDEXED"
            return unindexed_paths[target_file]

        def target_at_location(key):
            if key is None:
                return "", "NAME_NOT_RESOLVED"
            target_file, line, column = key
            target_text = contents.get(target_file)
            offset = offset_at(target_text, line, column) if target_text is not None else None
            indexed_key = (target_file, offset)
            target_id = by_location.get(indexed_key, "")
            return target_id, "" if target_id else unindexed_reason(indexed_key)

        co_definitions = {}

        def resolves_together(anchor, observed):
            if anchor not in co_definitions:
                _, line, column = anchor
                locations = definitions(observed[anchor], {"line": line, "character": column})
                known = {definition_location(location)[1] for location in locations}
                known.discard(None)
                co_definitions[anchor] = known
            return observed.keys() <= co_definitions[anchor]

        def classify_definitions(locations):
            if len(locations) == 1:
                target_path, key, _ = definition_location(locations[0])
                target_id, reason = target_at_location(key)
                return target_id, reason, target_path, key

            observed = {}
            matches = {}
            reasons = set()
            target_path = ""
            for location in locations:
                target_file, key, target_document = definition_location(location)
                if key in observed:
                    continue
                if not observed:
                    target_path = target_file
                    path_key = key[0] if key is not None else ""
                elif key is None or key[0] != path_key:
                    target_path = ""
                observed[key] = target_document
                candidate, reason = target_at_location(key)
                if candidate:
                    matches[candidate] = key
                else:
                    reasons.add(reason)

            # Pyright lists overload signatures before their indexed implementation.
            # Only merge distinct locations that it also resolves from a declaration.
            if len(matches) == 1:
                candidate, anchor = next(iter(matches.items()))
                if len(observed) == 1 or resolves_together(anchor, observed):
                    return candidate, "", target_path, anchor
            elif not matches:
                anchor = next(iter(observed))
                if target_path and reasons == {"LOCAL_BINDING_NOT_INDEXED", "LOCAL_TARGET_NOT_INDEXED"}:
                    return "", "LOCAL_TARGET_NOT_INDEXED", target_path, anchor
                if len(reasons) == 1:
                    reason = next(iter(reasons))
                    if len(observed) == 1 or (target_path and reason.startswith("LOCAL_")):
                        return "", reason, target_path, anchor
                    # (0, 0) can name the module, not a signature in an overload family.
                    if target_path and all(key[1:] != (0, 0) for key in observed):
                        anchor = next((key for key in observed if resolves_together(key, observed)), None)
                        if anchor is not None:
                            return "", reason, target_path, anchor
            return "", "AMBIGUOUS_DEFINITION", target_path, None

        missing_members = {}
        testinfra = _testinfra_contract(parsed, site_packages)
        missing_testinfra = []
        function_nodes = (ast.FunctionDef, ast.AsyncFunctionDef)
        references, imports, unresolved = [], [], []
        for path in files:
            text, tree, line_starts = parsed[path]
            relative = path.relative_to(root).as_posix()
            fixture_test = args.include_tests and is_test_path(relative)
            if tree is None:
                unresolved.append({"file": relative, "reason": "PARSE_ERROR", "start": 0, "startLine": 1})
                continue
            module_id = next((row["id"] for row in symbols if row["file"] == relative and row["kind"] == "module"), "")

            document_uri = uri(path)
            anchors = runtime_anchors.get(path, {})
            runtime_references = {}

            def runtime_call_target(node, start):
                if not anchors or not isinstance(node, ast.Name) or node.id not in anchors:
                    return ""
                guard = runtime_call_guard(node)
                symbol_id, selection, guard_import_line = anchors[node.id]
                if guard is None or guard.lineno <= max(guard_import_line, selection["start"]["line"] + 1):
                    return ""
                if symbol_id not in runtime_references:
                    if len(runtime_references) >= RUNTIME_CALL_ANCHOR_LIMIT:
                        return ""
                    references_at_anchor = runtime_references[symbol_id] = set()
                    anchor = {"uri": document_uri, "range": selection}
                    if definitions(document_uri, selection["start"]) == [anchor]:
                        locations = lsp.request("textDocument/references", {
                            "textDocument": {"uri": document_uri}, "position": selection["start"],
                            "context": {"includeDeclaration": True}}) or []
                        if anchor in locations:
                            references_at_anchor.update(range_key(loc["range"]) for loc in locations
                                                        if loc["uri"] == document_uri)
                end = line_starts[node.end_lineno - 1] + node.end_col_offset
                use = node.lineno - 1, utf16_column(text, start), node.end_lineno - 1, utf16_column(text, end)
                return symbol_id if use in runtime_references[symbol_id] else ""

            def definition_target(offset, node=None):
                locations = definitions(document_uri, position(text, offset))
                if not locations:
                    target_id = runtime_call_target(node, offset)
                    return target_id, "" if target_id else "NAME_NOT_RESOLVED", "", None
                return classify_definitions(locations)

            def import_name_offset(alias):
                name = alias.asname or alias.name
                alias_line = max(1, getattr(alias, "lineno", node.lineno))
                alias_column = max(0, getattr(alias, "col_offset", node.col_offset))
                search_start = line_starts[min(alias_line - 1, len(line_starts) - 1)] + alias_column
                line_end = text.find("\n", search_start)
                if line_end < 0:
                    line_end = len(text)
                offset = text.find(name, search_start, line_end)
                if offset < 0:
                    offset = text.find(name, line_starts[node.lineno - 1] + node.col_offset)
                return offset if offset >= 0 else search_start

            for node in ast.walk(tree):
                if isinstance(node, (ast.Import, ast.ImportFrom)):
                    # Only `from x import y` names a module; `import x` has none.
                    package = getattr(node, "module", None) or ""
                    for alias in node.names:
                        target_id, _, _, _ = definition_target(import_name_offset(alias))
                        imports.append({"file": relative, "sourceId": module_id,
                                        "requestedPackage": package or alias.name,
                                        "requestedSymbol": alias.name,
                                        "targetId": target_id,
                                        **point(node, line_starts, text)})
                # An attribute is an occurrence like any other. Skipping them
                # made `box.get()` invisible: no edge, and no unresolved row
                # either, so find_references answered COMPLETE over a call the
                # source makes. Pyright resolves a member at its name, so the
                # occurrence is asked exactly like a bare name and refused the
                # same way when it does not resolve.
                if isinstance(node, ast.Name) and isinstance(getattr(node, "ctx", None), ast.Load):
                    occurrences = [(point(node, line_starts, text), node.id, None)]
                elif isinstance(node, ast.Attribute) and isinstance(getattr(node, "ctx", None), ast.Load):
                    occurrences = [(attribute_point(node, line_starts, text), node.attr, None)]
                elif is_quoted_annotation(node):
                    # Pyright resolves a forward reference where it is written,
                    # inside the quotes, so each name is asked at its own offset
                    # like any other occurrence.
                    occurrences = [(span(text, offset, len(name)), name, kind)
                                   for name, offset, kind in quoted_names(node, text, point(node, line_starts, text)["start"])]
                else:
                    continue
                for occurrence, requested, quoted_kind in occurrences:
                    target_id, reason, target_path, _ = definition_target(occurrence["start"], node)
                    if not target_id:
                        # The enclosing declaration owns its failures too: a row
                        # attributed to the module says the file could not resolve
                        # something, which is a coarser fact than the one observed.
                        row = {"file": relative,
                               "sourceId": target_at(str(path), occurrence["start"]) or module_id,
                               "requestedSymbol": requested,
                               "reason": reason,
                               "detail": target_path,
                               **occurrence}
                        unresolved.append(row)
                        # Injected parameter types can supply members, not undeclared names.
                        if fixture_test and reason == "NAME_NOT_RESOLVED" and isinstance(node, ast.Attribute):
                            missing_members.setdefault(path, []).append((row, node))
                        if testinfra is not None and reason == "NAME_NOT_RESOLVED" and (
                                requested in _TI_MEMBERS or quoted_kind is not None or isinstance(node, ast.Name)
                                and (is_type_position(node) or isinstance(node.parent, ast.Call)
                                     and node.parent.func is node)):
                            missing_testinfra.append((row, node))
                        continue
                    parent = getattr(node, "parent", None)
                    kind = "REFERENCES"
                    if quoted_kind:
                        kind = quoted_kind
                    elif isinstance(parent, ast.Call) and parent.func is node:
                        kind = "CALLS_DIRECT"
                    elif isinstance(parent, ast.ClassDef) and node in parent.bases:
                        kind = "EXTENDS"
                    elif isinstance(parent, ast.Return):
                        kind = "RETURNS_FUNCTION" if target_id in function_symbol_ids else "REFERENCES"
                    elif is_type_position(node):
                        kind = "TYPE_USES"
                    elif isinstance(parent, (ast.Assign, ast.AnnAssign, ast.NamedExpr)):
                        kind = "ASSIGNS_FUNCTION" if target_id in function_symbol_ids else "REFERENCES"
                    elif (isinstance(parent, ast.Call) and node in parent.args or
                          isinstance(parent, ast.keyword) and parent.arg is not None and
                          isinstance(getattr(parent, "parent", None), ast.Call)):
                        kind = "PASSES_AS_CALLBACK" if target_id in function_symbol_ids else "REFERENCES"
                    # The enclosing declaration, not the module: a reference belongs
                    # to whoever makes it. Attributing every one to the module made
                    # find_references answer at file granularity, and it fabricated
                    # relations that the source does not contain -- `class
                    # ElectricVehicle(Vehicle)` was published as the module itself
                    # extending Vehicle, as an EXACT edge.
                    source_id = target_at(str(path), occurrence["start"]) or module_id
                    if source_id == target_id and kind != "CALLS_DIRECT":
                        continue
                    references.append({"file": relative, "sourceId": source_id,
                                       "targetId": target_id, "kind": kind,
                                       **occurrence, "text": requested})

        def fixture_uses(path, changed):
            affected = {}
            for row, node in missing_members.get(path, ()):
                if row["reason"] != "NAME_NOT_RESOLVED" or row["startLine"] in changed:
                    continue
                while hasattr(node, "parent"):
                    node = node.parent
                    if not isinstance(node, function_nodes):
                        continue
                    if node not in affected:
                        groups = node.args.posonlyargs, node.args.args, node.args.kwonlyargs
                        affected[node] = any(arg.lineno in changed for group in groups for arg in group)
                    if affected[node]:
                        yield row
                        break

        pending = []
        overlay_bounds = {}
        host_seeds = set()
        overlays = (fixture_overlays(root, parsed, site_packages, testinfra, host_seeds)
                    if missing_members or (missing_testinfra and args.include_tests) else {})
        if missing_testinfra:
            flow = _TestinfraFlow(root, parsed, host_seeds)
            proven = [(row, target) for row, node in missing_testinfra
                      if (target := flow.member(node, row["requestedSymbol"])) is not None]
            located = _testinfra_definitions(root, testinfra, {target for _, target in proven}, lsp, definitions)
            for row, target in proven:
                if target in located:
                    row["reason"], row["detail"] = "TESTINFRA_EXTERNAL_DEFINITION", located[target]
        if overlays:
            for path, (overlay, changed) in overlays.items():
                uses = list(fixture_uses(path, changed))
                if not uses:
                    continue
                text, _, lines = parsed[path]
                document_uri = uri(path)
                pending.append((document_uri, text, uses))
                overlay_bounds[compare_path(path)] = (len(lines), changed)
                lsp.notify("textDocument/didChange", {
                    "textDocument": {"uri": document_uri, "version": 2},
                    "contentChanges": [{"text": overlay}]})

        def original_location(location):
            _, key, _ = definition_location(location)
            if key is None:
                return False
            if key[0] not in overlay_bounds:
                return True
            limit, changed = overlay_bounds[key[0]]
            selection = location.get("targetSelectionRange") or location.get("range") or {}
            start = key[1] + 1
            end = selection.get("end", {}).get("line", key[1]) + 1
            if not 1 <= start <= end <= limit:
                return False
            return start not in changed if start == end else not any(start <= line <= end for line in changed)

        if pending:
            co_definitions.clear()
            published = {row["id"]: row for row in symbols}
            for document_uri, text, uses in pending:
                for row in uses:
                    locations = definitions(document_uri, {
                        "line": row["startLine"] - 1, "character": utf16_column(text, row["start"])})
                    if not locations or not all(original_location(location) for location in locations):
                        continue
                    target_id, reason, target_path, key = classify_definitions(locations)
                    if target_id:
                        target = published[target_id]
                        if (target["kind"] != "module"
                                and (target["startLine"], target["startColumn"]) == (key[1] + 1, key[2])):
                            row["reason"] = "PYTEST_FIXTURE_LOCAL_DEFINITION"
                            row["detail"] = f"{target['file']}:{target['startLine']} {target['qualifiedName']}"
                    elif reason == "EXTERNAL_DEFINITION" and key is not None:
                        row["reason"] = "PYTEST_FIXTURE_EXTERNAL_DEFINITION"
                        row["detail"] = f"{target_path}:{key[1] + 1}:{key[2] + 1} {row['requestedSymbol']}"

        local_construction_definitions(root, parsed, symbols, by_location, references, unresolved)

        # Keep character offsets for LSP navigation; publish byte offsets for source slices.
        if byte_offsets:
            for rows in (symbols, references, imports, unresolved):
                for row in rows:
                    offsets = byte_offsets.get(row["file"])
                    if offsets is not None:
                        text = parsed[root / row["file"]][0]
                        for field in ("start", "end"):
                            if field in row:
                                index = row[field]
                                row[field + "Column"] = utf16_column(text, index)
                                row[field] = offsets[index]
        result = {"version": 1, "authoritative": True, "analyzer": args.analyzer, "repository": root.name,
                  "language": "python", "package": {"name": root.name, "rootPath": str(root)},
                  "files": [{"path": path.relative_to(root).as_posix()} for path in files],
                  "symbols": symbols, "references": references, "imports": imports,
                  "unresolved": unresolved}
        json.dump(result, sys.stdout, separators=(",", ":"))
        sys.stdout.write("\n")
    finally:
        lsp.close()


if __name__ == "__main__":
    main()
