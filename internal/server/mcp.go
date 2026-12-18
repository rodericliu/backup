package server

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/rodericliu/backup/internal/server/assistant"
	"github.com/rodericliu/backup/internal/version"
)

// The MCP endpoint lets MCP clients (Claude Code, Cursor, opencode, …) use
// the assistant's read-only tools with a personal API token. It implements
// the Streamable HTTP transport statelessly: every POST carries one
// JSON-RPC message and is answered with application/json, without
// sessions or server-sent events.

// MCPPath is the MCP endpoint on the web listener.
const MCPPath = "/mcp"

// mcpVersions are the supported MCP protocol versions, newest first.
var mcpVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

// mcpToolTimeout bounds one tool call.
const mcpToolTimeout = 30 * time.Second

// JSON-RPC error codes.
const (
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
)

type rpcMessage struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id,omitzero"`
	Method  string         `json:"method"`
	Params  jsontext.Value `json:"params,omitzero"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return e.Message }

func rpcErr(code int, format string, args ...any) *rpcError {
	return &rpcError{Code: code, Message: fmt.Sprintf(format, args...)}
}

type rpcResponse struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Result  any            `json:"result,omitzero"`
	Error   *rpcError      `json:"error,omitzero"`
}

var rpcNullID = jsontext.Value("null")

func writeRPCError(w http.ResponseWriter, status int, id jsontext.Value, code int, format string, args ...any) error {
	return writeJSON(w, status, rpcResponse{JSONRPC: "2.0", ID: id, Error: rpcErr(code, format, args...)})
}

// serveMCP is the MCP endpoint. It does not exist unless mcp.enabled is
// set, rejects cross-origin requests to prevent DNS rebinding, and
// authenticates personal API tokens.
func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request) error {
	if !s.cfg.MCP.Enabled {
		return notFound("page")
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if u, err := url.Parse(origin); err != nil || u.Host != r.Host {
			return newError(http.StatusForbidden, "FORBIDDEN", "cross-origin request")
		}
	}
	if r.Method != http.MethodPost {
		// No server-sent event stream and no sessions to delete.
		w.Header().Set("Allow", http.MethodPost)
		return newError(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "the MCP endpoint only accepts POST")
	}
	return s.requireAPIToken(s.mcpMessage)(w, r)
}

// mcpMessage handles one JSON-RPC message.
func (s *Server) mcpMessage(w http.ResponseWriter, r *http.Request) error {
	// Clients announce the negotiated version after initialize. An
	// unsupported version is refused with 400 and a plain JSON-RPC error,
	// which clients of newer, handshake-free versions take as the signal to
	// fall back to initialize.
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !slices.Contains(mcpVersions, v) {
		return writeRPCError(w, http.StatusBadRequest, rpcNullID, rpcInvalidRequest,
			"unsupported MCP protocol version %q; supported: %s", v, strings.Join(mcpVersions, ", "))
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return writeRPCError(w, http.StatusBadRequest, rpcNullID, rpcParseError, "read body: %v", err)
	}
	body = bytes.TrimSpace(body)
	if len(body) > 0 && body[0] == '[' {
		return writeRPCError(w, http.StatusBadRequest, rpcNullID, rpcInvalidRequest, "JSON-RPC batches are not supported")
	}
	var msg rpcMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		return writeRPCError(w, http.StatusBadRequest, rpcNullID, rpcParseError, "invalid JSON: %v", err)
	}
	if msg.JSONRPC != "2.0" {
		return writeRPCError(w, http.StatusBadRequest, orNull(msg.ID), rpcInvalidRequest, `jsonrpc must be "2.0"`)
	}
	// Notifications (such as notifications/initialized) and responses to
	// server requests, which this server never sends, need no answer.
	if msg.Method == "" || len(msg.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return nil
	}
	result, err := s.mcpCall(r, &msg)
	resp := rpcResponse{JSONRPC: "2.0", ID: msg.ID, Result: result}
	if err != nil {
		re, ok := errors.AsType[*rpcError](err)
		if !ok {
			return err
		}
		resp.Result, resp.Error = nil, re
	}
	return writeJSON(w, http.StatusOK, resp)
}

func orNull(id jsontext.Value) jsontext.Value {
	if len(id) == 0 {
		return rpcNullID
	}
	return id
}

func (s *Server) mcpCall(r *http.Request, msg *rpcMessage) (any, error) {
	switch msg.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(msg.Params, &p)
		v := mcpVersions[0]
		if slices.Contains(mcpVersions, p.ProtocolVersion) {
			v = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "backup", "title": "MySQL 从库备份平台", "version": version.Version},
			"instructions":    s.mcpInstructions(r),
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		tools := s.assistantTools()
		out := make([]map[string]any, len(tools))
		for i, t := range tools {
			out[i] = map[string]any{
				"name": t.Name, "description": t.Description, "inputSchema": t.Parameters,
				"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": false},
			}
		}
		return map[string]any{"tools": out}, nil
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments jsontext.Value `json:"arguments"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return nil, rpcErr(rpcInvalidParams, "invalid params: %v", err)
		}
		tools := s.assistantTools()
		i := slices.IndexFunc(tools, func(t assistant.Tool) bool { return t.Name == p.Name })
		if i < 0 {
			return nil, rpcErr(rpcInvalidParams, "unknown tool %q", p.Name)
		}
		start := time.Now()
		text, isError := assistant.RunTool(r.Context(), &tools[i], p.Name, string(p.Arguments), mcpToolTimeout)
		s.log.Info("mcp tool call", "user", currentUser(r).Username, "tool", p.Name, "error", isError,
			"duration", time.Since(start).Round(time.Millisecond))
		// Tool failures are results the model can read and act on, not
		// protocol errors.
		return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isError}, nil
	}
	return nil, rpcErr(rpcMethodNotFound, "method %q not found", msg.Method)
}

// mcpInstructions tells the client's model how to read the tool results.
func (s *Server) mcpInstructions(r *http.Request) string {
	return fmt.Sprintf(`MySQL 从库备份平台（backup）的只读查询工具：主机、项目、备份任务、备份链、事件时间线、统计和恢复方案。工具不能修改任何东西。
- 时间按平台时区 %s 显示，“今天”“本周”等也按它计算，一周从周一开始。
- 结果中的 url、chains_url、guide_url 是站内路径，完整地址为 https://%s 加上该路径。
- 用户给出的项目名可能不完整，先用 find_projects 确认；有多个候选时请用户选择。
- success 和 warning 都算备份成功，warning 表示成功但有告警。`, s.cfg.Location, r.Host)
}
