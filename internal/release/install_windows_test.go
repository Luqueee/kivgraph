//go:build windows

package release_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The installer runs in a separate PowerShell process with HKCU redirected
// inside that process, so even a failed test cannot modify the real user PATH.
func TestWindowsInstallerPathConsent(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	if err := os.WriteFile(source, []byte("package main\nimport \"fmt\"\nfunc main(){fmt.Println(\"1.2.3\")}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "fixture.exe")
	build := exec.Command("go", "build", "-o", exe, source)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v\n%s", err, out)
	}
	binary, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"bin/kivgraph.exe":           binary,
		"bin/kivgraph-ts-worker.cmd": []byte("@echo off\r\n"),
		"bin/lbug_shared.dll":        []byte("fixture"),
	}
	var manifest strings.Builder
	for name, data := range files {
		fmt.Fprintf(&manifest, "%x  %s\n", sha256.Sum256(data), name)
	}
	files["SHA256SUMS"] = []byte(manifest.String())
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	for name, data := range files {
		w, err := zw.Create("kivgraph-windows-amd64/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := fmt.Sprintf("%x  kivgraph-windows-amd64.zip\n", sha256.Sum256(archive.Bytes()))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "kivgraph-windows-amd64.zip":
			if _, err := w.Write(archive.Bytes()); err != nil {
				t.Errorf("writing archive: %v", err)
			}
		case "SHA256SUMS":
			if _, err := w.Write([]byte(sum)); err != nil {
				t.Errorf("writing checksums: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	installer, err := filepath.Abs(filepath.Join("..", "..", "scripts", "install.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(dir, "run.ps1")
	if err := os.WriteFile(wrapper, []byte(windowsInstallerWrapper), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, answer          string
		interactive, approved bool
	}{
		{"approved", "y", true, true},
		{"refused", "n", true, false},
		{"noninteractive", "y", false, false},
		{"percent", "y", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caseDir := filepath.Join(dir, tc.name)
			bin := filepath.Join(caseDir, "custom launcher")
			if tc.name == "percent" {
				bin = filepath.Join(caseDir, "%SystemRoot%")
			}
			result := filepath.Join(dir, tc.name+".json")
			cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", wrapper)
			cmd.Env = append(os.Environ(), "INSTALL_SCRIPT="+installer, "KIVGRAPH_INSTALL_ROOT="+filepath.Join(caseDir, "install"), "KIVGRAPH_BIN_DIR="+bin, "KIVGRAPH_RELEASE_BASE_URL="+server.URL, "KIVGRAPH_VERSION=v1.2.3", "KIVGRAPH_CONFIGURE=0", "KIVGRAPH_TELEMETRY=0", "TEST_RESULT="+result, "TEST_ANSWER="+tc.answer, fmt.Sprintf("TEST_INTERACTIVE=%t", tc.interactive))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("installer: %v\n%s", err, out)
			}
			data, err := os.ReadFile(result)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				User, Session string
				Prompts       int
			}
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			base := `C:\Other;%SystemRoot%\System32`
			wantUser, wantSession, wantPrompts := base, `C:\Session`, 0
			if tc.interactive && tc.name != "percent" {
				wantPrompts = 2
			}
			if tc.approved {
				wantUser += ";" + bin
				wantSession += ";" + bin
				wantPrompts = 1
			}
			if got.User != wantUser || got.Session != wantSession || got.Prompts != wantPrompts {
				t.Fatalf("PATH after two installs = %+v, want user %q, session %q, prompts %d", got, wantUser, wantSession, wantPrompts)
			}
		})
	}
}

const windowsInstallerWrapper = `
$ErrorActionPreference = 'Stop'
Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
using Microsoft.Win32.SafeHandles;
public static class TestNative {
    [DllImport("advapi32.dll")] public static extern int RegOverridePredefKey(UIntPtr key, SafeRegistryHandle replacement);
    [DllImport("kernel32.dll", SetLastError=true)] public static extern bool AllocConsole();
    [DllImport("kernel32.dll", SetLastError=true)] public static extern bool FreeConsole();
    [DllImport("kernel32.dll", CharSet=CharSet.Unicode, SetLastError=true)] public static extern IntPtr CreateFile(string name, uint access, uint share, IntPtr security, uint creation, uint flags, IntPtr template);
    [DllImport("kernel32.dll", SetLastError=true)] public static extern bool SetStdHandle(int which, IntPtr handle);
}
'@
$keyName = 'KivgraphInstallerTest-' + [guid]::NewGuid().ToString('N')
$key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey($keyName)
$environment = $key.CreateSubKey('Environment')
$environment.SetValue('Path', 'C:\Other;%SystemRoot%\System32', [Microsoft.Win32.RegistryValueKind]::ExpandString)
$environment.Dispose()
$hkcu = [UIntPtr]::new([uint64]::Parse('FFFFFFFF80000001', [Globalization.NumberStyles]::HexNumber))
if ([TestNative]::RegOverridePredefKey($hkcu, $key.Handle) -ne 0) { throw 'cannot isolate HKCU' }
try {
    if ($env:TEST_INTERACTIVE -eq 'true') {
        [void][TestNative]::FreeConsole()
        if (-not [TestNative]::AllocConsole()) { throw 'cannot allocate test console' }
        $inputHandle = [TestNative]::CreateFile('CONIN$', [uint32]3221225472, 3, [IntPtr]::Zero, 3, 0, [IntPtr]::Zero)
        if (-not [TestNative]::SetStdHandle(-10, $inputHandle)) { throw 'cannot attach test input' }
    }
    $env:PATH = 'C:\Session'
    $script:prompts = 0
    function global:Read-Host([string]$Prompt) { $script:prompts++; return $env:TEST_ANSWER }
    $installer = Get-Content -LiteralPath $env:INSTALL_SCRIPT -Raw
    Invoke-Expression $installer
    Invoke-Expression $installer
    $environment = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment')
    $userPath = $environment.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    $environment.Dispose()
    @{ User = $userPath; Session = $env:PATH; Prompts = $script:prompts } | ConvertTo-Json | Set-Content -LiteralPath $env:TEST_RESULT
}
finally {
    [void][TestNative]::RegOverridePredefKey($hkcu, $null)
    $key.Dispose()
    [Microsoft.Win32.Registry]::CurrentUser.DeleteSubKeyTree($keyName)
}
`
