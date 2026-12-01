package pythonloader

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestPyrightFixtureOverlaySelection(t *testing.T) {
	const script = `
import ast
import importlib.util
import os
from pathlib import Path
import re
import sys
from textwrap import dedent

spec = importlib.util.spec_from_file_location('fixture_worker', sys.argv[1])
worker = importlib.util.module_from_spec(spec)
spec.loader.exec_module(worker)
for key in ('PYTEST_ADDOPTS', 'PYTEST_PLUGINS', 'PYTEST_DISABLE_PLUGIN_AUTOLOAD'):
    os.environ.pop(key, None)
base = Path(sys.argv[2])
root, site = base / 'project', base / 'site-packages'
parsed = {}

def write(path, source):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(dedent(source).lstrip('\n'), encoding='utf-8')
    if path.is_relative_to(root) and path.suffix == '.py':
        text = path.read_text(encoding='utf-8')
        parsed[path] = text, ast.parse(text), worker.starts(text)

write(site / 'pytest/__init__.py', '''
    from _pytest.fixtures import fixture
    from _pytest.capture import CaptureFixture
    from _pytest.monkeypatch import MonkeyPatch
    raise AssertionError('the worker must not import pytest')
''')
write(site / '_pytest/tmpdir.py', '''
    from pathlib import Path
    from _pytest.fixtures import fixture
    @fixture
    def tmp_path() -> Path: ...
''')
write(site / '_pytest/capture.py', '''
    from typing import Generator
    from _pytest.fixtures import fixture
    class CaptureFixture: ...
    @fixture
    def capsys() -> Generator[CaptureFixture[str]]: ...
''')
write(site / '_pytest/monkeypatch.py', '''
    from typing import Generator
    from _pytest.fixtures import fixture
    class MonkeyPatch: ...
    @fixture
    def monkeypatch() -> Generator[MonkeyPatch]: ...
''')
write(root / 'conftest.py', '''
    from pytest import fixture as fx
    class RootService: ...
    @fx(name='service')
    def root_service() -> RootService:
        return RootService()
''')
write(root / 'child/conftest.py', '''
    import pytest as pt
    @pt.fixture(name='tmp_path')
    def unknown_override():
        return object()
''')
write(root / 'shared.py', '''
    import pytest as pt
    class Imported: ...
    @pt.fixture
    def exported():
        return Imported()
''')
write(root / 'test_shapes.py', '''
    import pytest as pt
    from pytest import mark as marks
    from shared import exported as aliased
    _KivgraphPytest0 = 'already in use'
    raise AssertionError('the worker must not import tests')

    class Provider: ...
    class Guest: ...
    class ClassService: ...
    path_param = marks.parametrize
    factory = pt.fixture

    @factory
    def provider(monkeypatch):
        instance = Provider()
        try:
            yield instance
        finally:
            cleanup()

    @factory
    def make_guests():
        def prepare(names):
            instances = {}
            for name in names:
                instances[name] = Guest()
            return 0, instances
        return prepare

    @factory
    def ambiguous():
        def prepare(names):
            instances = {}
            for name in names:
                instances[name] = Guest()
            instances.update(other())
            return 0, instances
        return prepare

    @factory
    def captured_type(Guest):
        def prepare():
            return Guest()
        return prepare

    def helper(tmp_path, provider):
        return tmp_path, provider

    def test_contract(tmp_path, capsys, provider, make_guests, ambiguous, captured_type, service, aliased):
        return '🦘', tmp_path.name

    @path_param('tmp_path, provider', [(1, 2)], indirect=['provider'])
    def test_mixed(tmp_path, provider):
        return tmp_path, provider

    @path_param(argnames='tmp_path', argvalues=[0], indirect=True)
    def test_indirect(tmp_path):
        return tmp_path.name

    def test_rebound(tmp_path, capsys, *, monkeypatch=None):
        tmp_path = 1
        def update():
            nonlocal capsys
            capsys = 0
        return tmp_path

    class TestLocal:
        @factory(name='service')
        def scoped(self) -> ClassService:
            return ClassService()

        def test_class(self, service):
            return service
''')
write(root / 'child/test_override.py', '''
    def test_override(tmp_path, service):
        return tmp_path, service
''')
write(root / 'child/test_dynamic.py', '''
    import pytest
    NAME = 'service'
    @pytest.fixture(name=NAME)
    def which():
        return object()
    def test_not_proven(tmp_path, service):
        return tmp_path, service
''')
write(root / 'hooks/conftest.py', '''
    def pytest_generate_tests(metafunc):
        metafunc.parametrize('tmp_path', [0])
''')
write(root / 'hooks/test_hook.py', '''
    def test_hook(tmp_path):
        return tmp_path
''')
write(root / 'custom/pytest.ini', '''
    [pytest]
    addopts = -p optional_plugin
''')
write(root / 'custom/test_configured.py', '''
    def test_configured(tmp_path):
        return tmp_path
''')

assert worker.fixture_overlays(root, parsed, ()) == {}, 'pytest is not installed'
rows = worker.fixture_overlays(root, parsed, (site,))
assert set(rows) == {root / 'test_shapes.py', root / 'child/test_override.py'}, rows.keys()

def observed(path):
    text, changed = rows[path]
    baseline = parsed[path][0].split('\n')
    lines = text.split('\n')
    assert all(lines[i] == original for i, original in enumerate(baseline) if i + 1 not in changed)
    tree = ast.parse(text)
    aliases = {}
    for stmt in tree.body:
        if stmt.lineno <= len(baseline):
            continue
        if isinstance(stmt, ast.ImportFrom):
            alias, = stmt.names
            assert alias.asname not in parsed[path][0]
            aliases[alias.asname] = stmt.module + '.' + alias.name
        if isinstance(stmt, ast.Assign):
            aliases[stmt.targets[0].id] = stmt.value.id
    result, annotated_lines = {}, set()
    for node in ast.walk(tree):
        if not isinstance(node, ast.FunctionDef):
            continue
        annotations = {}
        for arg in (*node.args.args, *node.args.kwonlyargs):
            if arg.annotation and arg.lineno in changed:
                annotations[arg.arg] = re.sub(r'\b\w+\b',
                    lambda match: aliases.get(match[0], match[0]), ast.unparse(arg.annotation))
                annotated_lines.add(arg.lineno)
        if annotations:
            result[node.name] = annotations
    assert changed == annotated_lines
    return result

assert observed(root / 'test_shapes.py') == {
    'provider': {'monkeypatch': 'pytest.MonkeyPatch'},
    'test_contract': {'tmp_path': 'pathlib.Path', 'capsys': 'pytest.CaptureFixture[builtins.str]',
                      'provider': 'Provider', 'make_guests': 'typing.Callable[..., builtins.tuple[builtins.object, builtins.dict[builtins.object, Guest]]]',
                      'service': 'conftest.RootService', 'aliased': 'shared.Imported'},
    'test_mixed': {'provider': 'Provider'},
    'test_indirect': {'tmp_path': 'pathlib.Path'},
    'test_class': {'service': 'ClassService'},
}, observed(root / 'test_shapes.py')
assert observed(root / 'child/test_override.py') == {'test_override': {'service': 'conftest.RootService'}}

write(site / 'installed_plugin.dist-info/entry_points.txt', '[pytest11]\nplugin = installed_plugin\n')
write(site / 'installed_plugin.py', '''
    def pytest_generate_tests(metafunc):
        metafunc.parametrize('provider', [1])
''')
rows = worker.fixture_overlays(root, parsed, (site,))
assert 'provider' not in observed(root / 'test_shapes.py')['test_contract']
write(site / 'installed_plugin.py', '''
    def pytest_configure(config):
        config.pluginmanager.register(configured_plugin())
''')
assert worker.fixture_overlays(root, parsed, (site,)) == {}
(site / 'installed_plugin.dist-info/entry_points.txt').unlink()
os.environ['PYTEST_PLUGINS'] = 'another_plugin'
assert worker.fixture_overlays(root, parsed, (site,)) == {}
`
	worker := filepath.Join("..", "..", "python-worker", "pyright_index.py")
	cmd := exec.Command("python3", "-B", "-c", script, worker, t.TempDir())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture selection: %v\n%s", err, output)
	}
}
