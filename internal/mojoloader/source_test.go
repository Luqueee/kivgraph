package mojoloader

import (
	"bufio"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/Luqueee/kivgraph/internal/facts"
)

func TestMojoModuleNameUsesOnlyItsOwnExtension(t *testing.T) {
	for path, want := range map[string]string{
		"src/kernel.mojo":    "src.kernel",
		"src/Kernel.MOJO":    "src.Kernel",
		"src/kernel.rs.mojo": "src.kernel.rs",
	} {
		d := &document{source: newSource(path, "")}
		var payload facts.SemanticPayload
		d.declare(&payload, nil)
		if got := payload.Symbols[0].QualifiedName; got != want {
			t.Errorf("%s: module name = %q, want %q", path, got, want)
		}
	}
}

func TestEscapedIdentifierDoesNotExtendFunctionScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file.mojo")
	text := "def first():\n    var `(` = 0\ndef second():\n    target()\ndef target():\n    pass\n"
	d := &document{source: newSource("file.mojo", text), uri: fileURI(path)}
	name := func(line, end int) sourceRange { return sourceRange{position{line, 4}, position{line, end}} }
	var payload facts.SemanticPayload
	d.declare(&payload, []documentSymbol{
		{Name: "first", Detail: "def first()", Kind: 12, Range: name(0, 9), SelectionRange: name(0, 9)},
		{Name: "second", Detail: "def second()", Kind: 12, Range: name(2, 10), SelectionRange: name(2, 10)},
		{Name: "target", Detail: "def target()", Kind: 12, Range: name(4, 10), SelectionRange: name(4, 10)},
	})
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	deadline := time.Now().Add(5 * time.Second)
	if err := clientConn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := serverConn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		server := &client{in: serverConn, out: bufio.NewReader(serverConn)}
		var msg rpcMessage
		if err := readFrame(server.out, &msg); err != nil {
			done <- err
			return
		}
		done <- server.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": location{URI: d.uri, Range: name(4, 10)}})
	}()
	c := &client{in: clientConn, out: bufio.NewReader(clientConn)}
	r := name(3, 10)
	from, to, ok := d.span(r)
	if !ok {
		t.Fatal("invalid call range")
	}
	if err := d.resolveUse(c, map[string]*document{path: d}, &payload, r, from, to, "target", "function"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(payload.References) != 1 || payload.References[0].SourceID != d.selections[name(2, 10)].id || payload.References[0].TargetID != d.selections[name(4, 10)].id {
		t.Fatalf("reference = %+v, want second -> target", payload.References)
	}
}
