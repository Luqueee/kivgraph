package pythonloader

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Luqueee/kivgraph/internal/toolchain"
	"github.com/Luqueee/kivgraph/internal/workspace"
)

func TestPyrightTestinfraContract(t *testing.T) {
	analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
	if analyzer == "" {
		analyzer, _ = exec.LookPath("pyright-langserver")
	}
	if analyzer == "" {
		t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
	}
	for _, key := range []string{"PYTEST_ADDOPTS", "PYTEST_PLUGINS", "PYTEST_DISABLE_PLUGIN_AUTOLOAD"} {
		t.Setenv(key, "")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const site = ".venv/lib/python3.11/site-packages/"
	const fixtures = `import pytest as pt

def test_contract(host):
    value = host.run("ignored")
    return value.stdout.strip().endswith("ok"), value.rc

def test_dynamic(host):
    return host.file("not a declared method")

@pt.mark.parametrize("host", [None])
def test_direct(host):
    return host.run("not a fixture")

@pt.mark.parametrize("host", [None], indirect=True)
def test_indirect(host):
    return host.check_output("ignored").lower()

def test_shadow(host):
    host = replacement()
    return host.run("not the fixture")

def test_default(host=None):
    return host.run("not requested")

class TestOverride:
    @pt.fixture(name="host")
    def mocked(self):
        return replacement()
    def test_local(self, host):
        return host.run("overridden")
`
	const helpers = `from dataclasses import dataclass
from testinfra import get_host as make_host
import testinfra as ti

@dataclass(frozen=True)
class Guest:
    provider: ti.host.Host

def inspect_bundle(bundle):
    label, guest = bundle
    result = guest.provider.run("ignored")
    return result.stdout.strip(), result.rc

def build():
    factory = make_host
    return "guest", Guest(factory("local://"))

def use():
    return inspect_bundle(bundle=build())

def fake(get_host):
    return get_host("local://").run("function argument")

def mixed(instance):
    return instance.run("mixed callers")

def choices():
    mixed(make_host("local://"))
    mixed(replacement())

def callback(instance):
    return instance.run("escaped callback")

def escape():
    register(callback)
    callback(make_host("local://"))
`
	const noFixture = "def test_missing(host):\n    return host.run('not the selected fixture')\n"
	for name, text := range map[string]string{
		"pyproject.toml":                       "[tool.basedpyright]\nvenvPath = '.'\nvenv = '.venv'\n",
		"test_contract.py":                     fixtures,
		"helpers.py":                           helpers,
		"override/conftest.py":                 "import pytest\n@pytest.fixture\ndef _testinfra_host():\n    return replacement()\n",
		"override/test_override.py":            noFixture,
		"disabled/pytest.ini":                  "[pytest]\naddopts = -p no:pytest11.testinfra\n",
		"disabled/test_off.py":                 noFixture,
		site + "pytest/__init__.py":            "def fixture(**kwargs): ...\ndef mark(): ...\n",
		site + "pytest/py.typed":               "",
		site + "testinfra/py.typed":            "",
		site + "testinfra/backend/__init__.py": "",
		site + "pytest_testinfra-1.0.dist-info/entry_points.txt": "[pytest11]\npytest11.testinfra = testinfra.plugin\n",
		site + "testinfra/__init__.py": `from pathlib import Path
from testinfra.host import get_host, get_hosts
Path(__file__).with_suffix('.ran').touch()
`,
		site + "testinfra/host.py": `import testinfra.backend
import testinfra.backend.base
class Host:
    def run(self, command: str) -> testinfra.backend.base.CommandResult: ...
    def check_output(self, command: str) -> str: ...
    @classmethod
    def get_host(cls, value: str) -> 'Host': ...
    @classmethod
    def get_hosts(cls, values: list[str]) -> list['Host']: ...
get_host = Host.get_host
get_hosts = Host.get_hosts
`,
		site + "testinfra/backend/base.py": `import dataclasses

@dataclasses.dataclass
class CommandResult:
    @property
    def stdout(self) -> str: ...
    @property
    def stderr(self) -> str: ...
    @property
    def rc(self) -> int: ...
`,
		site + "testinfra/plugin.py": `from typing import cast
import pytest
import testinfra
import testinfra.host

@pytest.fixture(scope="module")
def _testinfra_host(request) -> testinfra.host.Host:
    return cast(testinfra.host.Host, request.param)

@pytest.fixture(scope="module")
def host(_testinfra_host) -> testinfra.host.Host:
    return _testinfra_host

def pytest_generate_tests(metafunc):
    if "_testinfra_host" in metafunc.fixturenames:
        params = testinfra.get_hosts(["local://"])
        params = sorted(params, key=lambda x: x.backend.get_pytest_id())
        metafunc.parametrize("_testinfra_host", params, indirect=True)
`,
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	payload, err := RunWithOptions(ctx, Options{
		AnalyzerMode:    "exact",
		AnalyzerCommand: toolchain.PyrightAnalyzerCommand(analyzer),
		PythonPath:      "python3",
		IncludeTests:    true,
	}, workspace.Repository{Name: "testinfra-contract", Path: root, RealPath: root}, filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	const reason = "TESTINFRA_EXTERNAL_DEFINITION"
	const missing = "NAME_NOT_RESOLVED"
	type use struct {
		file string
		line int
		name string
	}
	host := filepath.Join(root, site, "testinfra/host.py")
	result := filepath.Join(root, site, "testinfra/backend/base.py")
	want := map[use]string{
		{"test_contract.py", 4, "run"}:           host + ":4:9 testinfra.host.Host.run",
		{"test_contract.py", 5, "stdout"}:        result + ":6:9 testinfra.backend.base.CommandResult.stdout",
		{"test_contract.py", 5, "strip"}:         " builtins.str.strip",
		{"test_contract.py", 5, "endswith"}:      " builtins.str.endswith",
		{"test_contract.py", 5, "rc"}:            result + ":10:9 testinfra.backend.base.CommandResult.rc",
		{"test_contract.py", 16, "check_output"}: host + ":5:9 testinfra.host.Host.check_output",
		{"test_contract.py", 16, "lower"}:        " builtins.str.lower",
		{"helpers.py", 11, "run"}:                host + ":4:9 testinfra.host.Host.run",
		{"helpers.py", 12, "stdout"}:             result + ":6:9 testinfra.backend.base.CommandResult.stdout",
		{"helpers.py", 12, "strip"}:              " builtins.str.strip",
		{"helpers.py", 12, "rc"}:                 result + ":10:9 testinfra.backend.base.CommandResult.rc",
	}
	negative := map[use]bool{
		{"test_contract.py", 8, "file"}:         true,
		{"test_contract.py", 12, "run"}:         true,
		{"test_contract.py", 20, "run"}:         true,
		{"test_contract.py", 23, "run"}:         true,
		{"test_contract.py", 30, "run"}:         true,
		{"helpers.py", 22, "run"}:               true,
		{"helpers.py", 25, "run"}:               true,
		{"helpers.py", 32, "run"}:               true,
		{"override/test_override.py", 2, "run"}: true,
		{"disabled/test_off.py", 2, "run"}:      true,
	}
	for _, row := range payload.Unresolved {
		key := use{row.File, row.StartLine, row.RequestedSymbol}
		if detail, ok := want[key]; ok {
			if row.Reason != reason || (row.Detail != detail && !(strings.HasPrefix(detail, " ") && strings.HasSuffix(row.Detail, detail) && strings.Contains(row.Detail, "builtins.pyi:"))) {
				t.Errorf("unexpected contract diagnostic: %+v, want %s", row, detail)
			}
			delete(want, key)
		} else if negative[key] {
			if row.Reason != missing || row.Detail != "" {
				t.Errorf("acquired a target without a proven Testinfra receiver: %+v", row)
			}
			delete(negative, key)
		} else if row.Reason == reason && row.RequestedSymbol != "Host" && row.RequestedSymbol != "factory" {
			t.Errorf("unexpected contract diagnostic: %+v", row)
		}
	}
	if len(want) != 0 || len(negative) != 0 {
		t.Errorf("missing contract sites: %v; missing negative sites: %v", want, negative)
	}
	if _, err := os.Stat(filepath.Join(root, site, "testinfra/__init__.ran")); !os.IsNotExist(err) {
		t.Errorf("the installed plugin code must not execute (marker stat: %v)", err)
	}
}
