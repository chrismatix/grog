package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/chrismatix/grog/internal/config"
	"github.com/chrismatix/grog/internal/loading"
)

var errExit = errors.New("language server exit")

// Serve runs the grog language server over an LSP stdio transport.
func Serve(context context.Context, reader io.Reader, writer io.Writer) error {
	server := &server{reader: bufio.NewReader(reader), writer: writer, documents: map[string]string{}, workspaceLabels: map[string][]indexedLabel{}}
	return server.run(context)
}

type server struct {
	reader          *bufio.Reader
	writer          io.Writer
	documents       map[string]string
	workspaceLabels map[string][]indexedLabel
	watchFiles      bool
	// relativePatterns records whether the client accepts LSP RelativePattern watchers.
	relativePatterns bool
	shutdown         bool
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (server *server) run(context context.Context) error {
	for {
		select {
		case <-context.Done():
			return context.Err()
		default:
		}
		request, operationError := server.readMessage()
		if operationError != nil {
			if errors.Is(operationError, io.EOF) {
				return nil
			}
			return operationError
		}
		if operationError := server.handle(request); operationError != nil {
			if errors.Is(operationError, errExit) && server.shutdown {
				return nil
			}
			return operationError
		}
	}
}

func (server *server) readMessage() (message, error) {
	var length int
	foundLength := false
	for {
		line, operationError := server.reader.ReadString('\n')
		if operationError != nil {
			return message{}, operationError
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(parts[0]), "Content-Length") {
			length, operationError = strconv.Atoi(strings.TrimSpace(parts[1]))
			if operationError != nil {
				return message{}, fmt.Errorf("parse Content-Length: %w", operationError)
			}
			foundLength = true
		}
	}
	if !foundLength {
		return message{}, fmt.Errorf("missing Content-Length")
	}
	if length < 0 {
		return message{}, fmt.Errorf("invalid Content-Length %d", length)
	}
	payload := make([]byte, length)
	if _, operationError := io.ReadFull(server.reader, payload); operationError != nil {
		return message{}, operationError
	}
	var request message
	if operationError := json.Unmarshal(payload, &request); operationError != nil {
		return message{}, operationError
	}
	return request, nil
}

func (server *server) handle(request message) error {
	if request.Method == "" {
		return nil
	}
	if server.shutdown && request.Method != "exit" {
		return server.respondError(request.ID, -32600, "server has shut down")
	}
	switch request.Method {
	case "initialize":
		var params initializeParams
		_ = json.Unmarshal(request.Params, &params)
		server.watchFiles = params.Capabilities.Workspace.DidChangeWatchedFiles.DynamicRegistration
		server.relativePatterns = params.Capabilities.Workspace.DidChangeWatchedFiles.RelativePatternSupport
		return server.respond(request.ID, map[string]any{
			"serverInfo": map[string]any{"name": "grog"},
			"capabilities": map[string]any{
				"positionEncoding":       "utf-16",
				"textDocumentSync":       1,
				"hoverProvider":          true,
				"definitionProvider":     true,
				"documentSymbolProvider": true,
				"completionProvider": map[string]any{
					"triggerCharacters": []string{"(", ",", "=", "\"", "'", ":", "_", "/", "."},
				},
				"signatureHelpProvider": map[string]any{"triggerCharacters": []string{"(", ","}},
			}})
	case "shutdown":
		server.shutdown = true
		return server.respond(request.ID, nil)
	case "exit":
		return errExit
	case "initialized":
		if !server.watchFiles {
			return nil
		}
		return server.registerWatchedFiles("grog-register-watch-files")
	case "$/cancelRequest", "$/setTrace":
		return nil
	case "textDocument/didOpen", "textDocument/didChange", "textDocument/didSave", "textDocument/didClose":
		return server.handleDocumentSync(request)
	case "workspace/didChangeWatchedFiles":
		var params didChangeWatchedFilesParams
		_ = json.Unmarshal(request.Params, &params)
		return server.handleWatchedFileChanges(params.Changes)
	case "textDocument/completion", "textDocument/hover", "textDocument/signatureHelp", "textDocument/definition", "textDocument/documentSymbol":
		return server.handleFeatureRequest(request)
	default:
		if len(request.ID) > 0 {
			return server.respondError(request.ID, -32601, "method not found")
		}
		return nil
	}
}

func (server *server) handleDocumentSync(request message) error {
	switch request.Method {
	case "textDocument/didOpen":
		var params didOpenParams
		if operationError := json.Unmarshal(request.Params, &params); operationError != nil {
			return nil
		}
		server.documents[params.TextDocument.URI] = params.TextDocument.Text
		server.invalidateLabelIndexForDocument(params.TextDocument.URI)
		return server.publishDiagnosticsAfterChange(params.TextDocument.URI)
	case "textDocument/didChange":
		var params didChangeParams
		if operationError := json.Unmarshal(request.Params, &params); operationError != nil {
			return nil
		}
		if len(params.ContentChanges) > 0 {
			server.documents[params.TextDocument.URI] = params.ContentChanges[len(params.ContentChanges)-1].Text
		}
		server.invalidateLabelIndexForDocument(params.TextDocument.URI)
		return server.publishDiagnosticsAfterChange(params.TextDocument.URI)
	case "textDocument/didSave":
		var params textDocumentParams
		if operationError := json.Unmarshal(request.Params, &params); operationError != nil {
			return nil
		}
		server.invalidateLabelIndex()
		return server.publishDiagnosticsAfterChange(params.TextDocument.URI)
	case "textDocument/didClose":
		var params textDocumentParams
		if operationError := json.Unmarshal(request.Params, &params); operationError != nil {
			return nil
		}
		return server.handleDidClose(params.TextDocument.URI)
	}
	return nil
}

func (server *server) handleFeatureRequest(request message) error {
	switch request.Method {
	case "textDocument/completion":
		var params positionedTextDocumentParams
		if operationError := json.Unmarshal(request.Params, &params); operationError != nil {
			return server.respondError(request.ID, -32602, "invalid completion parameters")
		}
		return server.respond(request.ID, server.completionItems(params.TextDocument.URI, params.Position))
	case "textDocument/hover":
		var params positionedTextDocumentParams
		if operationError := json.Unmarshal(request.Params, &params); operationError != nil {
			return server.respondError(request.ID, -32602, "invalid hover parameters")
		}
		return server.respond(request.ID, server.hover(params.TextDocument.URI, params.Position))
	case "textDocument/signatureHelp":
		var params positionedTextDocumentParams
		if operationError := json.Unmarshal(request.Params, &params); operationError != nil {
			return server.respondError(request.ID, -32602, "invalid signature help parameters")
		}
		return server.respond(request.ID, signatureHelp(server.documentText(params.TextDocument.URI), params.Position))
	case "textDocument/definition":
		var params positionedTextDocumentParams
		if operationError := json.Unmarshal(request.Params, &params); operationError != nil {
			return server.respondError(request.ID, -32602, "invalid definition parameters")
		}
		return server.respond(request.ID, server.definition(params.TextDocument.URI, params.Position))
	case "textDocument/documentSymbol":
		var params textDocumentParams
		if operationError := json.Unmarshal(request.Params, &params); operationError != nil {
			return server.respondError(request.ID, -32602, "invalid document symbol parameters")
		}
		return server.respond(request.ID, server.documentSymbols(params.TextDocument.URI))
	}
	return nil
}

func (server *server) handleDidClose(uri string) error {
	fileName := filepath.Base(uriPath(uri))
	delete(server.documents, uri)
	server.invalidateLabelIndex()
	if operationError := server.notify("textDocument/publishDiagnostics", map[string]any{"uri": uri, "diagnostics": []diagnostic{}}); operationError != nil {
		return operationError
	}
	if loading.IsStarlarkSourceFile(fileName) || loading.IsPackageFile(fileName) {
		return server.publishOpenPackageDiagnostics("")
	}
	return nil
}

func (server *server) handleWatchedFileChanges(changes []fileEvent) error {
	server.invalidateLabelIndex()
	refreshBuildDiagnostics := false
	watchRegistrationChanged := false
	for _, change := range changes {
		path := uriPath(change.URI)
		fileName := filepath.Base(path)
		if strings.HasPrefix(fileName, "grog") && filepath.Ext(fileName) == ".toml" {
			previousEnvironmentFile := config.Global.EnvironmentVariablesFile
			if operationError := config.ReloadGlobalFromViper(); operationError != nil {
				return server.notify("window/showMessage", map[string]any{"type": 1, "message": "Failed to reload grog configuration: " + operationError.Error()})
			}
			watchRegistrationChanged = watchRegistrationChanged || previousEnvironmentFile != config.Global.EnvironmentVariablesFile
			refreshBuildDiagnostics = true
		}
		environmentFilePath := config.Global.EnvironmentVariablesFile
		if environmentFilePath != "" {
			if !filepath.IsAbs(environmentFilePath) {
				environmentFilePath = filepath.Join(config.Global.WorkspaceRoot, environmentFilePath)
			}
			if filepath.Clean(path) == filepath.Clean(environmentFilePath) {
				if operationError := config.ReloadGlobalFromViper(); operationError != nil {
					return server.notify("window/showMessage", map[string]any{"type": 1, "message": "Failed to reload grog configuration: " + operationError.Error()})
				}
				refreshBuildDiagnostics = true
			}
		}
		if loading.IsStarlarkSourceFile(fileName) || loading.IsPackageFile(fileName) {
			refreshBuildDiagnostics = true
		}
	}
	if server.watchFiles && watchRegistrationChanged {
		if operationError := server.refreshWatchedFiles(); operationError != nil {
			return operationError
		}
	}
	if refreshBuildDiagnostics {
		return server.publishOpenPackageDiagnostics("")
	}
	return nil
}

func (server *server) registerWatchedFiles(requestID string) error {
	return server.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      requestID,
		"method":  "client/registerCapability",
		"params": map[string]any{"registrations": []map[string]any{{
			"id": "grog-watch-files", "method": "workspace/didChangeWatchedFiles", "registerOptions": map[string]any{"watchers": watchedFileRegistrations(server.relativePatterns)},
		}}},
	})
}

func (server *server) refreshWatchedFiles() error {
	if operationError := server.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      "grog-unregister-watch-files",
		"method":  "client/unregisterCapability",
		"params": map[string]any{"unregisterations": []map[string]any{{
			"id": "grog-watch-files", "method": "workspace/didChangeWatchedFiles",
		}}},
	}); operationError != nil {
		return operationError
	}
	return server.registerWatchedFiles("grog-reregister-watch-files")
}

func (server *server) respond(requestID json.RawMessage, result any) error {
	return server.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(requestID), "result": result})
}

func (server *server) respondError(requestID json.RawMessage, code int, message string) error {
	if len(requestID) == 0 {
		return nil
	}
	return server.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(requestID), "error": map[string]any{"code": code, "message": message}})
}

func (server *server) notify(method string, params any) error {
	return server.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (server *server) write(value any) error {
	payload, operationError := json.Marshal(value)
	if operationError != nil {
		return operationError
	}
	_, operationError = fmt.Fprintf(server.writer, "Content-Length: %d\r\n\r\n%s", len(payload), payload)
	return operationError
}

type textDocument struct {
	URI  string `json:"uri"`
	Text string `json:"text"`
}
type initializeParams struct {
	Capabilities struct {
		Workspace struct {
			DidChangeWatchedFiles struct {
				DynamicRegistration    bool `json:"dynamicRegistration"`
				RelativePatternSupport bool `json:"relativePatternSupport"`
			} `json:"didChangeWatchedFiles"`
		} `json:"workspace"`
	} `json:"capabilities"`
}
type textDocumentIdentifier struct {
	URI string `json:"uri"`
}
type didOpenParams struct {
	TextDocument textDocument `json:"textDocument"`
}
type didChangeParams struct {
	TextDocument   textDocumentIdentifier `json:"textDocument"`
	ContentChanges []struct {
		Text string `json:"text"`
	} `json:"contentChanges"`
}
type textDocumentParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
}
type didChangeWatchedFilesParams struct {
	Changes []fileEvent `json:"changes"`
}

type fileEvent struct {
	URI string `json:"uri"`
}

type positionedTextDocumentParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
	Position     position               `json:"position"`
}

type diagnostic struct {
	Range    rangeValue `json:"range"`
	Severity int        `json:"severity"`
	Source   string     `json:"source"`
	Message  string     `json:"message"`
}
type rangeValue struct {
	Start position `json:"start"`
	End   position `json:"end"`
}
type position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}
