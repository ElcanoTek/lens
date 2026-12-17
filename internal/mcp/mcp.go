// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package mcp is Lens as an MCP server: POST /mcp (Streamable HTTP,
// stateless, JSON).
//
// This is how Fleet (or any MCP host) drives Lens: start a classification
// job, watch it, read results and fetch the files. Every tool is a thin
// adapter over internal/api, so the REST API and MCP cannot drift apart, and
// both authenticate with the same scoped bearer token (`lens token create`).
//
// Transport scope, deliberately small:
//
//   - Stateless. No Mcp-Session-Id is issued, every POST stands alone, and
//     responses are plain application/json (the spec allows a server to
//     answer with JSON instead of an SSE stream). GET and DELETE return 405
//     because there is no server-initiated stream or session to end.
//   - One JSON-RPC message per POST. Batches were removed from the protocol
//     in 2025-06-18 and are refused.
//   - Tools only (tools/list, tools/call), plus initialize and ping.
//     tools/list shows a token only the tools its scopes allow, and
//     tools/call re-checks the scope, so hiding is never the only gate.
//
// Uploads use a base64 string property declared with contentEncoding:
// base64. Fleet recognises that annotation and lets the model pass a
// workspace file reference instead of pasting bytes into context. Downloads
// hand back a short-lived signed URL that Fleet's download_url fetches into
// the workspace, for the same reason.
//
// The tool names, schemas, descriptions and server instructions live in
// tools.json, copied verbatim from the Python release: hosts and models key
// on that text, so it changes only deliberately.
package mcp

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/ElcanoTek/lens/internal/api"
	"github.com/ElcanoTek/lens/internal/apitoken"
)

// MaxBodyBytes caps one request: a 2 MiB upload is ~2.8 MB once
// base64-encoded.
const MaxBodyBytes = 4 * 1024 * 1024

//go:embed tools.json
var toolsJSON []byte

type toolDef struct {
	Name        string          `json:"name"`
	Scope       string          `json:"scope"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations json.RawMessage `json:"annotations"`

	properties []string
	required   []string
}

type definitions struct {
	Instructions string          `json:"instructions"`
	ServerInfo   json.RawMessage `json:"serverInfo"`
	// ProtocolVersions are the Streamable HTTP revisions, newest first. A
	// client asking for one of these gets it back; anything else gets the
	// newest, and the client decides whether it can proceed. 2024-11-05 is
	// deliberately absent: it used the old HTTP+SSE transport (a GET stream
	// plus a message endpoint), which this server does not implement, so
	// agreeing to it would strand the client.
	ProtocolVersions []string  `json:"protocolVersions"`
	Tools            []toolDef `json:"tools"`
}

var defs = loadDefinitions()

func loadDefinitions() definitions {
	var d definitions
	if err := json.Unmarshal(toolsJSON, &d); err != nil {
		panic("mcp: tools.json: " + err.Error())
	}
	for i := range d.Tools {
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(d.Tools[i].InputSchema, &schema); err != nil {
			panic("mcp: tools.json: " + err.Error())
		}
		for name := range schema.Properties {
			d.Tools[i].properties = append(d.Tools[i].properties, name)
		}
		d.Tools[i].required = schema.Required
	}
	return d
}

// SupportedProtocolVersions lists the protocol revisions served, newest first.
func SupportedProtocolVersions() []string { return slices.Clone(defs.ProtocolVersions) }

// ToolNames lists every tool, in listing order.
func ToolNames() []string {
	names := make([]string, len(defs.Tools))
	for i, t := range defs.Tools {
		names[i] = t.Name
	}
	return names
}

type handler func(r *http.Request, token *apitoken.Token, args map[string]any) (api.Body, error)

// Server is the /mcp endpoint.
type Server struct {
	api *api.API
	// MaxBodyBytes caps a request body (default MaxBodyBytes).
	MaxBodyBytes int64
	handlers     map[string]handler
}

// New returns the /mcp handler over a. Mount it with mux.Handle("/mcp", s).
func New(a *api.API) *Server {
	s := &Server{api: a, MaxBodyBytes: MaxBodyBytes}
	s.handlers = map[string]handler{
		"create_job": func(r *http.Request, t *apitoken.Token, args map[string]any) (api.Body, error) {
			return a.CreateJob(r, t, args, nil)
		},
		"get_job": func(r *http.Request, _ *apitoken.Token, args map[string]any) (api.Body, error) {
			return a.GetJob(r, args["job_id"])
		},
		"list_jobs": func(r *http.Request, _ *apitoken.Token, args map[string]any) (api.Body, error) {
			return a.ListJobs(r, args["status"], args["limit"])
		},
		"get_job_results": func(r *http.Request, _ *apitoken.Token, args map[string]any) (api.Body, error) {
			return a.JobResults(r, args["job_id"], api.ResultsQuery{
				Offset: args["offset"], Limit: args["limit"], Columns: args["columns"], Quality: args["quality"],
			})
		},
		"get_download_link": func(r *http.Request, t *apitoken.Token, args map[string]any) (api.Body, error) {
			kind := args["file"]
			if kind == nil || kind == "" {
				kind = "output"
			}
			return a.DownloadLink(r, t, args["job_id"], kind)
		},
		"cancel_job": func(r *http.Request, t *apitoken.Token, args map[string]any) (api.Body, error) {
			return a.CancelJob(r, t, args["job_id"])
		},
		"pause_job": func(r *http.Request, t *apitoken.Token, args map[string]any) (api.Body, error) {
			return a.PauseJob(r, t, args["job_id"])
		},
		"resume_job": func(r *http.Request, t *apitoken.Token, args map[string]any) (api.Body, error) {
			return a.ResumeJob(r, t, args["job_id"], args["front"])
		},
		"prioritize_job": func(r *http.Request, t *apitoken.Token, args map[string]any) (api.Body, error) {
			return a.PrioritizeJob(r, t, args["job_id"], args["position"])
		},
		"list_input_files": func(*http.Request, *apitoken.Token, map[string]any) (api.Body, error) {
			return a.ListInputFiles()
		},
		"get_options": func(r *http.Request, _ *apitoken.Token, _ map[string]any) (api.Body, error) {
			return a.GetOptions(r.Context())
		},
	}
	for _, t := range defs.Tools {
		if s.handlers[t.Name] == nil {
			panic("mcp: no handler for tool " + t.Name)
		}
	}
	return s
}

func findTool(name string) *toolDef {
	for i := range defs.Tools {
		if defs.Tools[i].Name == name {
			return &defs.Tools[i]
		}
	}
	return nil
}

type listedTool struct {
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations json.RawMessage `json:"annotations"`
}

func toolListing(token *apitoken.Token) []listedTool {
	out := []listedTool{}
	for _, t := range defs.Tools {
		if token.Allows(t.Scope) {
			out = append(out, listedTool{t.Name, t.Title, t.Description, t.InputSchema, t.Annotations})
		}
	}
	return out
}

// validateArguments makes the structural checks a host might skip; the API
// re-validates values.
func validateArguments(tool *toolDef, args map[string]any) error {
	var unknown []string
	for name := range args {
		if !slices.Contains(tool.properties, name) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return &api.Error{Status: http.StatusBadRequest, Code: "invalid_argument",
			Message: "Unknown argument(s): " + strings.Join(unknown, ", ")}
	}
	var missing []string
	for _, name := range tool.required {
		if v, ok := args[name]; !ok || v == nil || v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return &api.Error{Status: http.StatusBadRequest, Code: "invalid_argument",
			Message: "Missing required argument(s): " + strings.Join(missing, ", ")}
	}
	return nil
}

func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func textResult(body api.Body, isError bool) (map[string]any, error) {
	text, err := encodeJSON(body)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		// Hosts such as Fleet pass only text content to the model, so the
		// text carries the whole structured result.
		"content":           []any{map[string]any{"type": "text", "text": string(text)}},
		"structuredContent": json.RawMessage(text),
		"isError":           isError,
	}, nil
}

type rpcError struct {
	code    int
	message string
}

func (e *rpcError) Error() string { return e.message }

// describe renders a JSON value the way Python's f-string would show it.
func describe(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

func (s *Server) callTool(r *http.Request, token *apitoken.Token, params map[string]any) (map[string]any, error) {
	var tool *toolDef
	if name, isString := params["name"].(string); isString {
		tool = findTool(name)
	}
	if tool == nil || !token.Allows(tool.Scope) {
		return nil, &rpcError{-32602, "Unknown tool: " + describe(params["name"])}
	}
	rawArgs := params["arguments"]
	if rawArgs == nil {
		rawArgs = map[string]any{}
	}
	args, ok := rawArgs.(map[string]any)
	if !ok {
		return nil, &rpcError{-32602, "arguments must be an object"}
	}
	body, err := s.runTool(r, token, tool, args)
	if err != nil {
		var apiErr *api.Error
		if errors.As(err, &apiErr) {
			return textResult(apiErr.Body(), true)
		}
		// Report, never leak an internal error's detail to the caller.
		s.api.Logger().Error(fmt.Sprintf("MCP tool %s failed: %v", tool.Name, err))
		return textResult(api.InternalErrorBody(), true)
	}
	out := api.Body{"ok": true}
	for k, v := range body {
		out[k] = v
	}
	return textResult(out, false)
}

func (s *Server) runTool(r *http.Request, token *apitoken.Token, tool *toolDef, args map[string]any) (body api.Body, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	if err := validateArguments(tool, args); err != nil {
		return nil, err
	}
	return s.handlers[tool.Name](r, token, args)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	raw, err := encodeJSON(body)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, message string, status int) {
	if id == nil {
		id = json.RawMessage("null")
	}
	writeJSON(w, status, map[string]any{
		"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message},
	})
}

// originAllowed is the spec's DNS-rebinding guard: a browser Origin must be
// the configured public origin (LENS_PUBLIC_URL), or, when none is
// configured (local development), a page served from this machine.
// Server-to-server callers (Fleet) send none. The request's own Host is no
// evidence: a rebinding page names its own host in both Host and Origin.
func originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	got, err := url.Parse(origin)
	if err != nil || got.Host == "" {
		return false
	}
	if configured := api.ConfiguredPublicURL(); configured != "" {
		want, err := url.Parse(configured)
		return err == nil && strings.EqualFold(got.Scheme, want.Scheme) && strings.EqualFold(got.Host, want.Host)
	}
	return isLoopbackOrigin(got)
}

// isLoopbackOrigin reports whether an Origin names this machine, whatever
// its port.
func isLoopbackOrigin(u *url.URL) bool {
	name := strings.ToLower(u.Hostname())
	if name == "localhost" {
		return true
	}
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// ServeHTTP implements POST /mcp.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		// Stateless JSON server: no SSE stream to open and no session to end.
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !originAllowed(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Origin not allowed"})
		return
	}
	token, err := s.api.Authenticate(r)
	if err != nil {
		var apiErr *api.Error
		if errors.As(err, &apiErr) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="lens"`)
			writeJSON(w, http.StatusUnauthorized, apiErr.Body())
			return
		}
		s.api.Logger().Error("MCP token lookup failed: " + err.Error())
		writeJSON(w, http.StatusInternalServerError, api.InternalErrorBody())
		return
	}

	raw, err := api.ReadBodyCapped(r, s.MaxBodyBytes)
	if err != nil {
		var apiErr *api.Error
		if errors.As(err, &apiErr) {
			writeRPCError(w, nil, -32600, "Request too large", http.StatusRequestEntityTooLarge)
		} else {
			writeRPCError(w, nil, -32700, "Parse error", http.StatusBadRequest)
		}
		return
	}
	var decoded any
	if json.Unmarshal(raw, &decoded) != nil {
		writeRPCError(w, nil, -32700, "Parse error", http.StatusBadRequest)
		return
	}
	if _, isBatch := decoded.([]any); isBatch {
		writeRPCError(w, nil, -32600, "Batch requests are not supported", http.StatusBadRequest)
		return
	}
	var message map[string]json.RawMessage
	var version string
	if !isJSONObject(raw) || json.Unmarshal(raw, &message) != nil ||
		json.Unmarshal(message["jsonrpc"], &version) != nil || version != "2.0" {
		writeRPCError(w, nil, -32600, "Invalid Request", http.StatusBadRequest)
		return
	}
	id, hasID := message["id"]
	if !hasID {
		// Notifications (initialized, cancelled, …) and stray responses need
		// no reply.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var method string
	if json.Unmarshal(message["method"], &method) != nil {
		writeRPCError(w, id, -32600, "Invalid Request", http.StatusBadRequest)
		return
	}
	// Only an absent or null params means "none"; [] / false / 0 are invalid.
	params := map[string]any{}
	if rawParams, ok := message["params"]; ok && string(bytes.TrimSpace(rawParams)) != "null" {
		if !isJSONObject(rawParams) || json.Unmarshal(rawParams, &params) != nil {
			writeRPCError(w, id, -32602, "params must be an object", http.StatusOK)
			return
		}
	}

	var result any
	switch method {
	case "initialize":
		version := defs.ProtocolVersions[0]
		if requested, ok := params["protocolVersion"].(string); ok && slices.Contains(defs.ProtocolVersions, requested) {
			version = requested
		}
		result = map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      defs.ServerInfo,
			"instructions":    defs.Instructions,
		}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = map[string]any{"tools": toolListing(token)}
	case "tools/call":
		out, err := s.callTool(r, token, params)
		if err != nil {
			var rpc *rpcError
			if errors.As(err, &rpc) {
				writeRPCError(w, id, rpc.code, rpc.message, http.StatusOK)
				return
			}
			s.api.Logger().Error("MCP tools/call failed: " + err.Error())
			writeRPCError(w, id, -32603, "Internal error", http.StatusOK)
			return
		}
		result = out
	default:
		writeRPCError(w, id, -32601, "Method not found: "+method, http.StatusOK)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}
