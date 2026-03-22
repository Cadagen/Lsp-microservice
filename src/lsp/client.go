package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sourcegraph/jsonrpc2"
)

type ServerConfig struct {
	Command    string
	Args       []string
	Extensions []string
	SkipDirs   map[string]bool
	LanguageID string
}

var TypeScriptConfig = ServerConfig{
	Command:    "typescript-language-server",
	Args:       []string{"--stdio"},
	Extensions: []string{".ts", ".tsx"},
	SkipDirs:   map[string]bool{"node_modules": true, ".git": true, "dist": true, "build": true, ".next": true, ".turbo": true, "coverage": true},
	LanguageID: "typescript",
}

var GoConfig = ServerConfig{
	Command:    "gopls",
	Args:       []string{"serve"},
	Extensions: []string{".go"},
	SkipDirs:   map[string]bool{".git": true, "vendor": true},
	LanguageID: "go",
}

type Client struct {
	conn *jsonrpc2.Conn
	root string
	cfg  ServerConfig
}

type Location struct {
	File string
	Line int
	Col  int
}

type handler struct{}

func (h handler) Handle(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) {
	// Ignore server notifications
}

type textEdit struct {
	Range   lspRange `json:"range"`
	NewText string   `json:"newText"`
}

type position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type lspRange struct {
	Start position `json:"start"`
	End   position `json:"end"`
}

type documentChange struct {
	TextDocument struct {
		URI string `json:"uri"`
	} `json:"textDocument"`
	Edits []textEdit `json:"edits"`
}
type documentSymbol struct {
	Name           string           `json:"name"`
	Kind           int              `json:"kind"`
	Range          lspRange         `json:"range"`
	SelectionRange lspRange         `json:"selectionRange"`
	Children       []documentSymbol `json:"children"`
}

type symbolInformation struct {
	Name     string `json:"name"`
	Kind     int    `json:"kind"`
	Location struct {
		URI   string   `json:"uri"`
		Range lspRange `json:"range"`
	} `json:"location"`
}

type readWriteCloser struct {
	io.ReadCloser
	io.WriteCloser
	cmd *exec.Cmd
}

func (rwc readWriteCloser) Close() error {
	rwc.ReadCloser.Close()
	rwc.WriteCloser.Close()

	return rwc.cmd.Wait()
}

func NewClient(projectRoot string, cfg ServerConfig) (*Client, error) {
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}

	startError := cmd.Start()
	if startError != nil {
		return nil, fmt.Errorf("cannot start %s: %w", cfg.Command, err)
	}

	stream := jsonrpc2.NewBufferedStream(readWriteCloser{stdout, stdin, cmd}, jsonrpc2.VSCodeObjectCodec{})
	conn := jsonrpc2.NewConn(context.Background(), stream, handler{})

	c := &Client{conn: conn, root: projectRoot, cfg: cfg}

	initError := c.initialize()
	if initError != nil {
		c.Close()

		return nil, err
	}

	return c, nil
}

func (c *Client) Close() {
	c.conn.Call(context.Background(), "shutdown", nil, nil)
	c.conn.Notify(context.Background(), "exit", nil)
	c.conn.Close()
}

func (c *Client) initialize() error {
	rootURI := "file://" + c.root

	var result json.RawMessage

	err := c.conn.Call(context.Background(), "initialize", map[string]any{
		"processId": os.Getpid(),
		"rootUri":   rootURI,
		"workspaceFolders": []map[string]any{
			{"uri": rootURI, "name": filepath.Base(c.root)},
		},
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"references":     map[string]any{"dynamicRegistration": false},
				"rename":         map[string]any{"dynamicRegistration": false, "prepareSupport": true},
				"documentSymbol": map[string]any{"dynamicRegistration": false, "hierarchicalDocumentSymbolSupport": true},
			},
			"workspace": map[string]any{
				"workspaceFolders": true,
				"applyEdit":        true,
			},
		},
	}, &result)
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}

	if err := c.conn.Notify(context.Background(), "initialized", map[string]any{}); err != nil {
		return err
	}

	if err := c.openAllFiles(); err != nil {
		return err
	}

	var symbols json.RawMessage

	return c.conn.Call(context.Background(), "workspace/symbol", map[string]any{"query": ""}, &symbols)
}

func (c *Client) openAllFiles() error {
	return filepath.WalkDir(c.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			if c.cfg.SkipDirs[d.Name()] {
				return filepath.SkipDir
			}

			return nil
		}

		if !slices.Contains(c.cfg.Extensions, filepath.Ext(path)) {
			return nil
		}

		content, err := os.ReadFile(path)
		if err != nil {
			return nil
		}

		return c.conn.Notify(context.Background(), "textDocument/didOpen", map[string]any{
			"textDocument": map[string]any{
				"uri":        "file://" + path,
				"languageId": c.cfg.LanguageID,
				"version":    1,
				"text":       string(content),
			},
		})
	})
}

func (c *Client) FindReferences(file string, line, col int) ([]Location, error) {
	var result json.RawMessage

	err := c.conn.Call(context.Background(), "textDocument/references", map[string]any{
		"textDocument": map[string]any{"uri": "file://" + file},
		"position":     map[string]any{"line": line, "character": col},
		"context":      map[string]any{"includeDeclaration": true},
	}, &result)
	if err != nil {
		return nil, err
	}

	return parseLocations(result)
}

func (c *Client) FindSymbolPosition(file, symbolName string) (int, int, error) {
	var result json.RawMessage

	err := c.conn.Call(context.Background(), "textDocument/documentSymbol", map[string]any{
		"textDocument": map[string]any{"uri": "file://" + file},
	}, &result)
	if err == nil {
		if line, col, found := searchDocumentSymbols(result, symbolName); found {
			return line, col, nil
		}
	}

	return 0, 0, nil
}

func (c *Client) RenameSymbol(file string, line, col int, newName string) error {
	var prepareResult json.RawMessage

	err := c.conn.Call(context.Background(), "textDocument/prepareRename", map[string]any{
		"textDocument": map[string]any{"uri": "file://" + file},
		"position":     map[string]any{"line": line, "character": col},
	}, &prepareResult)
	if err != nil {
		return fmt.Errorf("cannot rename symbol at this position: %w", err)
	}

	if string(prepareResult) == "null" {
		return fmt.Errorf("symbol at %s:%d:%d cannot be renamed", file, line+1, col+1)
	}

	var workspaceEdit struct {
		Changes         map[string][]textEdit `json:"changes"`
		DocumentChanges []documentChange      `json:"documentChanges"`
	}

	err = c.conn.Call(context.Background(), "textDocument/rename", map[string]any{
		"textDocument": map[string]any{"uri": "file://" + file},
		"position":     map[string]any{"line": line, "character": col},
		"newName":      newName,
	}, &workspaceEdit)
	if err != nil {
		return fmt.Errorf("rename failed: %w", err)
	}

	if len(workspaceEdit.DocumentChanges) > 0 {
		for _, dc := range workspaceEdit.DocumentChanges {
			filePath := strings.TrimPrefix(dc.TextDocument.URI, "file://")

			if err := applyEdits(filePath, dc.Edits); err != nil {
				return fmt.Errorf("failed to apply edits to %s: %w", filePath, err)
			}
		}
	} else {
		for uri, edits := range workspaceEdit.Changes {
			filePath := strings.TrimPrefix(uri, "file://")

			if err := applyEdits(filePath, edits); err != nil {
				return fmt.Errorf("failed to apply edits to %s: %w", filePath, err)
			}
		}
	}

	return nil
}

func searchDocumentSymbols(raw json.RawMessage, name string) (int, int, bool) {
	var docSymbols []documentSymbol

	if err := json.Unmarshal(raw, &docSymbols); err == nil && len(docSymbols) > 0 && docSymbols[0].SelectionRange.Start.Line >= 0 {
		if line, col, ok := searchDocSymbolTree(docSymbols, name); ok {
			return line, col, true
		}
	}

	var symInfos []symbolInformation

	if err := json.Unmarshal(raw, &symInfos); err == nil {
		for _, s := range symInfos {
			if s.Name == name {
				return s.Location.Range.Start.Line, s.Location.Range.Start.Character, true
			}
		}
	}

	return 0, 0, false
}

func searchDocSymbolTree(symbols []documentSymbol, name string) (int, int, bool) {
	for _, s := range symbols {
		if s.Name == name {
			return s.SelectionRange.Start.Line, s.SelectionRange.Start.Character, true
		}

		if line, col, ok := searchDocSymbolTree(s.Children, name); ok {
			return line, col, ok
		}
	}

	return 0, 0, false
}

func parseLocations(raw json.RawMessage) ([]Location, error) {
	if string(raw) == "null " {
		return nil, nil
	}

	var lspLocs []struct {
		URI   string `json:"uri"`
		Range struct {
			Start struct {
				Line      int `json:"line"`
				Character int `json:"character"`
			} `json:"start"`
		} `json:"range"`
	}

	if err := json.Unmarshal(raw, &lspLocs); err != nil {
		return nil, err
	}

	var result []Location

	for _, l := range lspLocs {
		result = append(result, Location{
			File: strings.TrimPrefix(l.URI, "file://"),
			Line: l.Range.Start.Line,
			Col:  l.Range.Start.Character,
		})
	}

	return result, nil
}

func applyEdits(filePath string, edits []textEdit) error {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}

	lines := strings.Split(string(content), "\n")

	sorted := make([]textEdit, len(edits))
	copy(sorted, edits)

	for i, j := 0, len(sorted)-1; i < j; i, j = i+1, j-1 {
		sorted[i], sorted[j] = sorted[j], sorted[i]
	}

	for _, edit := range sorted {
		startLine := edit.Range.Start.Line
		startChar := edit.Range.Start.Character
		endLine := edit.Range.End.Line
		endChar := edit.Range.End.Character

		prefix := []rune(lines[startLine])[:startChar]
		suffix := []rune(lines[endLine])[endChar:]

		newLines := strings.Split(string(prefix)+edit.NewText+string(suffix), "\n")
		lines = append(lines[:startLine], append(newLines, lines[endLine+1:]...)...)
	}

	return os.WriteFile(filePath, []byte(strings.Join(lines, "\n")), 0644)
}
