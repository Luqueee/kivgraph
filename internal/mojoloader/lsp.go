package mojoloader

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Luqueee/kivgraph/internal/proctree"
)

const diagnosticsMethod = "textDocument/publishDiagnostics"

type position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type sourceRange struct {
	Start position `json:"start"`
	End   position `json:"end"`
}

type diagnostic struct {
	Range    sourceRange `json:"range"`
	Message  string      `json:"message"`
	Severity int         `json:"severity"`
}

func (d *diagnostic) UnmarshalJSON(data []byte) error {
	type coordinate struct {
		Line      *int `json:"line"`
		Character *int `json:"character"`
	}
	var value struct {
		Range *struct {
			Start *coordinate `json:"start"`
			End   *coordinate `json:"end"`
		} `json:"range"`
		Message  string `json:"message"`
		Severity int    `json:"severity"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if value.Range == nil || value.Range.Start == nil || value.Range.End == nil ||
		value.Range.Start.Line == nil || value.Range.Start.Character == nil ||
		value.Range.End.Line == nil || value.Range.End.Character == nil {
		return fmt.Errorf("diagnostic is missing its range coordinates")
	}
	d.Range = sourceRange{
		Start: position{Line: *value.Range.Start.Line, Character: *value.Range.Start.Character},
		End:   position{Line: *value.Range.End.Line, Character: *value.Range.End.Character},
	}
	d.Message, d.Severity = value.Message, value.Severity
	return nil
}

type rpcMessage struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

type client struct {
	in          io.Writer
	out         *bufio.Reader
	id          int
	diagnostics map[string][]diagnostic
}

func runServer(ctx context.Context, executable, root string, analyze func(*client) error) error {
	// The server reads imports from root but never runs with the checkout as its cwd.
	temp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return err
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(realRoot, temp)
	if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("mojo analyzer temporary directory %q is inside repository %q", temp, root)
	}
	dir, err := os.MkdirTemp(temp, "kivgraph-mojo-lsp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-log=error", "-I", root)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TMPDIR="+dir)
	proctree.Contain(cmd)
	var stderr stderrPrefix
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return err
	}
	release := proctree.Guard(cmd)
	defer release()
	stop := context.AfterFunc(ctx, func() {
		_ = in.Close()
		_ = out.Close()
	})
	defer stop()
	c := &client{in: in, out: bufio.NewReader(out), diagnostics: make(map[string][]diagnostic)}
	err = analyze(c)
	if parentErr := parent.Err(); parentErr != nil {
		err = parentErr
	} else if deadlineErr := ctx.Err(); deadlineErr != nil {
		err = fmt.Errorf("mojo analyzer deadline: %w", deadlineErr)
	}
	// All requests have completed. The read-only worker has nothing to flush,
	// and Mojo's shutdown RPC synchronously tears down every open compiler context.
	cancel()
	_ = cmd.Wait()
	if cmd.Cancel != nil {
		_ = cmd.Cancel()
	}
	if err != nil {
		if detail := strings.TrimSpace(string(stderr)); detail != "" {
			return fmt.Errorf("%w: %s", err, detail)
		}
	}
	return err
}

type stderrPrefix []byte

func (s *stderrPrefix) Write(p []byte) (int, error) {
	*s = append(*s, p[:min(len(p), 8192-len(*s))]...)
	return len(p), nil
}

func (c *client) notify(method string, params any) error {
	return c.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *client) call(method string, params, result any) error {
	if err := c.request(method, params, result); err != nil {
		return fmt.Errorf("mojo LSP %s: %w", method, err)
	}
	return nil
}

func (c *client) request(method string, params, result any) error {
	c.id++
	id := strconv.Itoa(c.id)
	if err := c.send(map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method, "params": params}); err != nil {
		return err
	}
	for {
		var msg rpcMessage
		if err := readFrame(c.out, &msg); err != nil {
			return err
		}
		if msg.Method != "" {
			if len(msg.ID) != 0 {
				if err := c.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "Method not supported"}}); err != nil {
					return err
				}
			} else if msg.Method == diagnosticsMethod {
				var notification struct {
					URI         string       `json:"uri"`
					Diagnostics []diagnostic `json:"diagnostics"`
				}
				if err := json.Unmarshal(msg.Params, &notification); err != nil {
					return fmt.Errorf("decode diagnostics: %w", err)
				}
				c.diagnostics[notification.URI] = notification.Diagnostics
			}
			continue
		}
		if string(msg.ID) != id {
			return fmt.Errorf("unexpected response ID %s, expected %s", msg.ID, id)
		}
		if len(msg.Error) != 0 && !bytes.Equal(msg.Error, []byte("null")) {
			return fmt.Errorf("request failed: %s", msg.Error)
		}
		if len(msg.Result) == 0 {
			return fmt.Errorf("response has no result")
		}
		if result != nil {
			return json.Unmarshal(msg.Result, result)
		}
		return nil
	}
}

func (c *client) send(message any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(c.in, "Content-Length: %d\r\n\r\n", len(data)); err != nil {
		return err
	}
	_, err = c.in.Write(data)
	return err
}

func readFrame(r *bufio.Reader, message *rpcMessage) error {
	length := 0
	for {
		line, err := r.ReadSlice('\n')
		if err != nil {
			return err
		}
		if bytes.Equal(line, []byte("\r\n")) {
			break
		}
		key, value, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			return fmt.Errorf("invalid LSP header")
		}
		if bytes.EqualFold(key, []byte("Content-Length")) {
			if length != 0 {
				return fmt.Errorf("duplicate LSP Content-Length")
			}
			length, err = strconv.Atoi(string(bytes.TrimSpace(value)))
			if err != nil || length <= 0 || length > 16<<20 {
				return fmt.Errorf("invalid LSP Content-Length: %q", bytes.TrimSpace(value))
			}
		}
	}
	if length == 0 {
		return fmt.Errorf("missing LSP Content-Length")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return err
	}
	if err := json.Unmarshal(body, message); err != nil {
		return err
	}
	if message.Version != "2.0" {
		return fmt.Errorf("unsupported JSON-RPC version %q", message.Version)
	}
	return nil
}
