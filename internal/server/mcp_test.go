package server

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rodericliu/backup/internal/api"
	"github.com/rodericliu/backup/internal/store"
)

type mcpResult struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Result  jsontext.Value `json:"result"`
	Error   *rpcError      `json:"error"`
}

// mcp posts a JSON-RPC message to /mcp with token and returns the status
// and the decoded response.
func (e *testEnv) mcp(token string, msg any, header ...string) (int, *mcpResult) {
	e.t.Helper()
	if token != "" {
		header = append(header, "Authorization", "Bearer "+token)
	}
	// Errors before JSON-RPC (401, 403, 404) have the web API's body.
	var raw jsontext.Value
	code := do(e.t, e.browser(), "POST", e.web.URL+MCPPath, msg, &raw, header...)
	var res mcpResult
	json.Unmarshal(raw, &res)
	return code, &res
}

func rpc(id any, method string, params any) map[string]any {
	m := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		m["params"] = params
	}
	return m
}

type toolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

// callTool calls a tool through /mcp and returns its text and error flag.
func (e *testEnv) callTool(token, name string, args any) (string, bool) {
	e.t.Helper()
	code, res := e.mcp(token, rpc(1, "tools/call", map[string]any{"name": name, "arguments": args}))
	if code != http.StatusOK || res.Error != nil {
		e.t.Fatalf("tools/call %s = %d %+v", name, code, res.Error)
	}
	var tr toolResult
	if err := json.Unmarshal(res.Result, &tr); err != nil || len(tr.Content) != 1 || tr.Content[0].Type != "text" {
		e.t.Fatalf("tools/call %s result %s: %v", name, res.Result, err)
	}
	return tr.Content[0].Text, tr.IsError
}

func TestMCPDisabled(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin()
	tok := e.createAPIToken(admin, "mcp", 30)
	if code, _ := e.mcp(tok.Token, rpc(1, "ping", nil)); code != http.StatusNotFound {
		t.Errorf("POST /mcp while disabled = %d, want 404", code)
	}
	if code := do(t, e.browser(), "GET", e.web.URL+MCPPath, nil, nil); code != http.StatusNotFound {
		t.Errorf("GET /mcp while disabled = %d, want 404", code)
	}
	var info ServerInfo
	if do(t, admin, "GET", e.api("/info"), nil, &info); info.MCP {
		t.Errorf("info = %+v", info)
	}
}

func TestMCP(t *testing.T) {
	e := newTestEnv(t)
	e.srv.cfg.MCP.Enabled = true
	admin := e.admin()
	_, reader := e.addUser(admin, "reader", store.UserRoleUser)
	token := e.createAPIToken(reader, "claude code", 30).Token

	var info ServerInfo
	if do(t, reader, "GET", e.api("/info"), nil, &info); !info.MCP {
		t.Errorf("info = %+v", info)
	}

	// Transport and authentication.
	if code, _ := e.mcp("", rpc(1, "ping", nil)); code != http.StatusUnauthorized {
		t.Errorf("without token = %d", code)
	}
	if code, _ := e.mcp("bk_invalid", rpc(1, "ping", nil)); code != http.StatusUnauthorized {
		t.Errorf("invalid token = %d", code)
	}
	if code := do(t, e.browser(), "GET", e.web.URL+MCPPath, nil, nil, "Authorization", "Bearer "+token); code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want 405", code)
	}
	if code, _ := e.mcp(token, rpc(1, "ping", nil), "Origin", "https://evil.example.com"); code != http.StatusForbidden {
		t.Errorf("cross-origin = %d, want 403", code)
	}

	// Lifecycle.
	code, res := e.mcp(token, rpc(1, "initialize", map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1"},
	}))
	var init struct {
		ProtocolVersion string                     `json:"protocolVersion"`
		Capabilities    map[string]map[string]bool `json:"capabilities"`
		ServerInfo      map[string]string          `json:"serverInfo"`
		Instructions    string                     `json:"instructions"`
	}
	if code != http.StatusOK || res.Error != nil || string(res.ID) != "1" || json.Unmarshal(res.Result, &init) != nil {
		t.Fatalf("initialize = %d %+v", code, res)
	}
	if init.ProtocolVersion != "2025-06-18" || init.ServerInfo["name"] != "backup" || init.Capabilities["tools"] == nil ||
		!strings.Contains(init.Instructions, "UTC") {
		t.Errorf("initialize result = %s", res.Result)
	}
	_, res = e.mcp(token, rpc("a", "initialize", map[string]any{"protocolVersion": "1900-01-01"}))
	if json.Unmarshal(res.Result, &init); init.ProtocolVersion != mcpVersions[0] || string(res.ID) != `"a"` {
		t.Errorf("initialize with an unknown version = %s %s", res.ID, res.Result)
	}
	if code, _ := e.mcp(token, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); code != http.StatusAccepted {
		t.Errorf("notification = %d, want 202", code)
	}
	if code, res := e.mcp(token, rpc(2, "ping", nil), "MCP-Protocol-Version", "2025-11-25"); code != http.StatusOK || string(res.Result) != "{}" {
		t.Errorf("ping = %d %+v", code, res)
	}
	// Clients of newer versions fall back to initialize on a plain 400.
	if code, res := e.mcp(token, rpc(3, "tools/list", nil), "MCP-Protocol-Version", "2026-07-28"); code != http.StatusBadRequest || res.Error == nil || res.Error.Code != rpcInvalidRequest {
		t.Errorf("unsupported version = %d %+v", code, res)
	}

	// JSON-RPC errors.
	for name, c := range map[string]struct {
		body       any
		status     int
		code       int
		nullID     bool
		wantResult bool
	}{
		"unknown method": {rpc(4, "resources/list", nil), http.StatusOK, rpcMethodNotFound, false, false},
		"unknown tool":   {rpc(5, "tools/call", map[string]any{"name": "drop_database"}), http.StatusOK, rpcInvalidParams, false, false},
		"bad params":     {rpc(6, "tools/call", []int{1}), http.StatusOK, rpcInvalidParams, false, false},
		"no version":     {map[string]any{"id": 7, "method": "ping"}, http.StatusBadRequest, rpcInvalidRequest, false, false},
		"batch":          {[]any{rpc(8, "ping", nil)}, http.StatusBadRequest, rpcInvalidRequest, true, false},
		"not JSON":       {"ping", http.StatusBadRequest, rpcParseError, true, false},
	} {
		code, res := e.mcp(token, c.body)
		if code != c.status || res.Error == nil || res.Error.Code != c.code || (c.nullID && string(res.ID) != "null") {
			t.Errorf("%s = %d %+v", name, code, res)
		}
	}

	// tools/list offers the assistant's tools.
	_, res = e.mcp(token, rpc(9, "tools/list", nil))
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
			Annotations map[string]any `json:"annotations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(res.Result, &list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" || tool.InputSchema["type"] != "object" || tool.Annotations["readOnlyHint"] != true {
			t.Errorf("tool %+v", tool)
		}
	}
	want := []string{"list_hosts", "get_host", "find_projects", "list_jobs", "backup_summary", "get_job", "latest_backups",
		"restore_plan", "list_chains", "job_events"}
	if !slices.Equal(names, want) {
		t.Errorf("tools = %v, want %v", names, want)
	}

	// A regular user's token calls the tools; failures are tool results.
	agent, hostID := e.setupHost(admin)
	var p ProjectView
	do(t, admin, "POST", e.api("/projects"), projectBody(hostID, "gays", "gays_maindb_slave", nil), &p)
	e.history(agent, e.clock.Now().Add(-6*time.Hour))
	if text, isErr := e.callTool(token, "find_projects", map[string]any{"query": "gays mysql slave"}); isErr || !strings.Contains(text, `"container":"gays_maindb_slave"`) {
		t.Errorf("find_projects = %v %s", isErr, text)
	}
	if text, isErr := e.callTool(token, "get_job", map[string]any{"job_id": "nope"}); !isErr || !strings.Contains(text, "not a UUID") {
		t.Errorf("get_job with a bad ID = %v %s", isErr, text)
	}
	if text, isErr := e.callTool(token, "list_hosts", nil); isErr || !strings.Contains(text, "backup-esh-01") {
		t.Errorf("list_hosts without arguments = %v %s", isErr, text)
	}

}

func TestChainAndEventTools(t *testing.T) {
	e := newTestEnv(t)
	e.srv.cfg.MCP.Enabled = true
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	e.srv.cfg.Location = shanghai
	admin := e.admin()
	token := e.createAPIToken(admin, "mcp", 30).Token
	agent, hostID := e.setupHost(admin)
	var p ProjectView
	do(t, admin, "POST", e.api("/projects"), projectBody(hostID, "gays", "gays_maindb_slave", nil), &p)
	t0 := e.clock.Now().Add(-6 * time.Hour)
	jobs := e.history(agent, t0)
	full := jobs[0]

	// Both tools are the assistant's too.
	var shared []string
	for _, tool := range e.srv.assistantTools() {
		shared = append(shared, tool.Name)
	}
	for _, name := range []string{"list_chains", "job_events"} {
		if !slices.Contains(shared, name) {
			t.Errorf("the assistant lacks %s", name)
		}
	}

	text, isErr := e.callTool(token, "list_chains", map[string]any{"project": "gays"})
	var chains struct {
		Project       string              `json:"project"`
		Host          string              `json:"host"`
		ChainsTotal   int                 `json:"chains_total"`
		Chains        []aiChain           `json:"chains"`
		PointsTotal   int                 `json:"restore_points_total"`
		RestorePoints []map[string]string `json:"restore_points"`
	}
	if err := json.Unmarshal([]byte(text), &chains); isErr || err != nil {
		t.Fatalf("list_chains = %v %s %v", isErr, text, err)
	}
	if chains.Project != "gays" || chains.Host != "backup-esh-01" || chains.ChainsTotal != 1 || chains.PointsTotal != 3 {
		t.Errorf("list_chains = %s", text)
	}
	if c := chains.Chains[0]; c.ID != full.ChainID.String() || c.Full != 1 || c.Incr != 3 || c.Counts["success"] != 2 ||
		c.Counts["warning"] != 1 || c.Counts["failed"] != 1 || c.Dir != "/data/backup/gays/20261028-0300-chain" || c.Size != "3.0 GiB" ||
		!strings.HasSuffix(c.StartedAt, "+08:00") {
		t.Errorf("chain = %+v", c)
	}
	if !strings.Contains(text, `"job_id":"`+jobs[2].ID.String()+`"`) || strings.Contains(text, jobs[3].ID.String()) {
		t.Errorf("restore points should list the warning job and not the failed one: %s", text)
	}
	if text, isErr := e.callTool(token, "list_chains", map[string]any{"project": "nosuch"}); !isErr || !strings.Contains(text, "no project matches") {
		t.Errorf("list_chains of an unknown project = %v %s", isErr, text)
	}

	// The timeline: status changes, 30 progress samples thinned to 20, a
	// cleanup, and a message whose password is redacted.
	events := []api.JobEvent{event(1, t0, api.EventStatus, map[string]any{"status": "running"})}
	for i := range 30 {
		events = append(events, event(int64(2+i), t0.Add(time.Duration(i+1)*time.Minute), api.EventProgress,
			api.Progress{CompressedBytes: int64(i+1) << 30, BytesPerSecond: 50 << 20, Elapsed: api.Duration(time.Duration(i+1) * time.Minute)}))
	}
	events = append(events,
		event(40, t0.Add(40*time.Minute), api.EventMessage, map[string]any{"text": "retry with password=s3cret"}),
		event(41, t0.Add(40*time.Minute), api.EventStatus, map[string]any{"status": "success"}),
		event(42, t0.Add(41*time.Minute), api.EventCleanup, api.CleanupEvent{ChainID: "0190d6f8-0000-7000-8000-000000000001", Dir: "/data/backup/gays/old-chain", LastAt: t0, Reason: "retention"}),
		event(43, t0.Add(42*time.Minute), api.EventStatus, nil),
	)
	if code := e.agentDo(agent, "POST", "/jobs/"+full.ID.String()+"/events", api.JobEvents{Events: events}, nil); code != http.StatusNoContent {
		t.Fatalf("post events = %d", code)
	}
	text, isErr = e.callTool(token, "job_events", map[string]any{"job_id": full.ID.String()})
	var timeline struct {
		Job      aiJob            `json:"job"`
		Total    int              `json:"total_events"`
		Omitted  int              `json:"progress_samples_omitted"`
		Timeline []map[string]any `json:"events"`
	}
	if err := json.Unmarshal([]byte(text), &timeline); isErr || err != nil {
		t.Fatalf("job_events = %v %s %v", isErr, text, err)
	}
	if timeline.Job.ID != full.ID.String() || timeline.Total != 35 || timeline.Omitted != 10 || len(timeline.Timeline) != 25 {
		t.Errorf("job_events: job %s, %d events, %d omitted, %d returned", timeline.Job.ID, timeline.Total, timeline.Omitted, len(timeline.Timeline))
	}
	first, last := timeline.Timeline[0], timeline.Timeline[len(timeline.Timeline)-1]
	if first["type"] != "status" || first["status"] != "running" || !strings.HasSuffix(first["at"].(string), "+08:00") || last["type"] != "status" {
		t.Errorf("first and last events = %v %v", first, last)
	}
	var progress []map[string]any
	for _, ev := range timeline.Timeline {
		switch ev["type"] {
		case "progress":
			progress = append(progress, ev)
		case "cleanup":
			if ev["dir"] != "/data/backup/gays/old-chain" || ev["reason"] != "retention" || !strings.HasSuffix(ev["last_backup_at"].(string), "+08:00") {
				t.Errorf("cleanup event = %v", ev)
			}
		case "message":
			if ev["text"] != "retry with password=[REDACTED]" {
				t.Errorf("message event = %v", ev)
			}
		}
	}
	if len(progress) != 20 || progress[0]["written"] != "1.0 GiB" || progress[19]["written"] != "30.0 GiB" || progress[0]["rate"] != "50.0 MiB/s" {
		t.Errorf("progress samples = %d %v … %v", len(progress), progress[0], progress[len(progress)-1])
	}
	if text, isErr := e.callTool(token, "job_events", map[string]any{"job_id": "0190d6f8-0000-7000-8000-000000000000"}); !isErr || !strings.Contains(text, "does not exist") {
		t.Errorf("job_events of an unknown job = %v %s", isErr, text)
	}
}
