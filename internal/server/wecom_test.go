package server

import (
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rodericliu/backup/internal/store"
)

const wecomKey = "6f0a1c2e-robot-key-9d8b"

// fakeWecom is a WeCom group robot that records the markdown messages.
type fakeWecom struct {
	*httptest.Server
	mu       sync.Mutex
	messages []string
	fail     bool
}

func newFakeWecom(t *testing.T) *fakeWecom {
	f := &fakeWecom{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			MsgType  string `json:"msgtype"`
			Markdown struct {
				Content string `json:"content"`
			} `json:"markdown"`
		}
		if err := json.UnmarshalRead(r.Body, &msg); err != nil || msg.MsgType != "markdown" || r.URL.Query().Get("key") != wecomKey {
			w.Write([]byte(`{"errcode":40008,"errmsg":"invalid message"}`))
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.fail {
			w.Write([]byte(`{"errcode":93000,"errmsg":"invalid webhook url"}`))
			return
		}
		f.messages = append(f.messages, msg.Markdown.Content)
		w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeWecom) webhook() string { return f.URL + "/cgi-bin/webhook/send?key=" + wecomKey }

func (f *fakeWecom) setFail(fail bool) {
	f.mu.Lock()
	f.fail = fail
	f.mu.Unlock()
}

// take returns and forgets the messages received.
func (f *fakeWecom) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.messages
	f.messages = nil
	return m
}

// notify runs the WeCom task and returns the messages it sent.
func (e *testEnv) notify(f *fakeWecom) []string {
	e.t.Helper()
	if err := e.srv.notifyWecom(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
	return f.take()
}

func TestWecomSettings(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin()
	f := newFakeWecom(t)

	var ws WecomSettings
	if code := do(t, admin, "GET", e.api("/settings/wecom"), nil, &ws); code != http.StatusOK || ws.Configured || ws.ReportTime != "09:00" {
		t.Fatalf("initial settings = %d %+v", code, ws)
	}
	for _, body := range []wecomRequest{
		{Report: true},
		{Webhook: "ftp://example.com/x"},
		{Webhook: f.webhook(), ReportTime: "25:00"},
		{Webhook: f.webhook(), WebURL: "bup.example.com"},
	} {
		if code := do(t, admin, "PUT", e.api("/settings/wecom"), body, nil); code != http.StatusBadRequest {
			t.Errorf("PUT %+v = %d, want 400", body, code)
		}
	}

	// A webhook can be tested before it is saved.
	var res WecomResult
	do(t, admin, "POST", e.api("/settings/wecom/test"), wecomTestRequest{Webhook: f.webhook()}, &res)
	if msgs := f.take(); !res.OK || len(msgs) != 1 || !strings.Contains(msgs[0], "测试消息") || !strings.Contains(msgs[0], "admin") {
		t.Errorf("test = %+v, messages %q", res, msgs)
	}
	do(t, admin, "POST", e.api("/settings/wecom/test"), wecomTestRequest{Webhook: f.URL + "/cgi-bin/webhook/send?key=wrong"}, &res)
	if res.OK || !strings.Contains(res.Error, "40008") {
		t.Errorf("test with a wrong key = %+v", res)
	}
	if code := do(t, admin, "POST", e.api("/settings/wecom/test"), nil, nil); code != http.StatusBadRequest {
		t.Errorf("test without a webhook = %d", code)
	}

	body := wecomRequest{Webhook: f.webhook(), WebURL: "https://bup.example.com/", Report: true, ReportTime: "8:30"}
	if code := do(t, admin, "PUT", e.api("/settings/wecom"), body, &ws); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
	if !ws.Configured || ws.WebURL != "https://bup.example.com" || ws.ReportTime != "08:30" || !ws.Report ||
		ws.UpdatedBy != "admin" || !strings.HasSuffix(ws.Hint, "…9d8b") || !ws.NextReport.Equal(time.Date(2026, 10, 29, 8, 30, 0, 0, time.UTC)) {
		t.Errorf("saved = %+v", ws)
	}
	// The robot key is neither returned nor stored in the clear.
	var raw string
	if err := e.storePool(t).QueryRow(t.Context(), "SELECT value::text FROM settings WHERE key = 'wecom'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(ws); strings.Contains(string(b), wecomKey) || strings.Contains(raw, wecomKey) {
		t.Errorf("robot key leaked: %s / %s", b, raw)
	}

	// Without a new webhook the saved one is kept and tested.
	if code := do(t, admin, "PUT", e.api("/settings/wecom"), wecomRequest{WebURL: "https://bup.example.com", ReportTime: "10:00"}, &ws); code != http.StatusOK ||
		!ws.Configured || ws.Report {
		t.Errorf("PUT without webhook = %d %+v", code, ws)
	}
	res = WecomResult{}
	do(t, admin, "POST", e.api("/settings/wecom/test"), nil, &res)
	if msgs := f.take(); !res.OK || len(msgs) != 1 || !strings.Contains(msgs[0], "(https://bup.example.com)") {
		t.Errorf("test of the saved webhook = %+v, messages %q", res, msgs)
	}

	_, user := e.addUser(admin, "viewer", store.UserRoleUser)
	if code := do(t, user, "GET", e.api("/settings/wecom"), nil, nil); code != http.StatusForbidden {
		t.Errorf("GET as user = %d", code)
	}

	if code := do(t, admin, "DELETE", e.api("/settings/wecom"), nil, &ws); code != http.StatusOK || ws.Configured {
		t.Errorf("DELETE = %d %+v", code, ws)
	}
	logs, _, err := e.store.AuditLogs(t.Context(), store.AuditFilter{TargetType: "setting"})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 3 || logs[0].Action != auditWecomDelete || logs[1].Action != auditWecomUpdate || logs[2].Detail["webhook_changed"] != true {
		t.Errorf("audit = %+v", logs)
	}
}

func TestWecomReport(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin()
	token, hostID := e.setupHost(admin)
	do(t, admin, "POST", e.api("/projects"), projectBody(hostID, "gays", "gays_maindb_slave", nil), nil)
	e.history(token, e.clock.Now().Add(-6*time.Hour))
	f := newFakeWecom(t)
	body := wecomRequest{Webhook: f.webhook(), WebURL: "https://bup.example.com", Report: true, ReportTime: "13:00"}
	do(t, admin, "PUT", e.api("/settings/wecom"), body, nil)

	if msgs := e.notify(f); len(msgs) != 0 {
		t.Fatalf("report before its time: %q", msgs)
	}
	e.clock.Add(time.Hour)
	e.agentDo(token, "POST", "/heartbeat", sampleHeartbeat(), nil)
	msgs := e.notify(f)
	if len(msgs) != 1 {
		t.Fatalf("messages at the report time = %q", msgs)
	}
	for _, want := range []string{
		"## 备份日报", "统计周期：2026-10-27 13:00 ~ 2026-10-28 13:00", "成功 **3**", `失败 **<font color="warning">1</font>**`,
		"跳过 1", "backup-esh-01 <font color=\"info\">在线</font>", "备份盘 12%", "gays（backup-esh-01）成功 3",
		"**失败明细**（1）", "xtrabackup 失败", "[详情](https://bup.example.com/jobs?id=", "[打开备份平台](https://bup.example.com)",
	} {
		if !strings.Contains(msgs[0], want) {
			t.Errorf("report lacks %q:\n%s", want, msgs[0])
		}
	}
	if msgs := e.notify(f); len(msgs) != 0 {
		t.Errorf("report sent twice: %q", msgs)
	}
	var ws WecomSettings
	do(t, admin, "GET", e.api("/settings/wecom"), nil, &ws)
	if !ws.NextReport.Equal(time.Date(2026, 10, 29, 13, 0, 0, 0, time.UTC)) || !ws.LastReportAt.Equal(e.clock.Now()) {
		t.Errorf("after the report: %+v", ws)
	}

	// A server down at the report time sends the newest missed report once.
	e.clock.Add(50 * time.Hour)
	admin = e.login("admin", "admin-password-1")
	msgs = e.notify(f)
	if len(msgs) != 1 || !strings.Contains(msgs[0], "统计周期：2026-10-29 13:00 ~ 2026-10-30 13:00") {
		t.Errorf("late report = %q", msgs)
	}

	var res WecomResult
	do(t, admin, "POST", e.api("/settings/wecom/report"), nil, &res)
	if msgs := f.take(); !res.OK || len(msgs) != 1 || !strings.Contains(msgs[0], "备份日报") {
		t.Errorf("report now = %+v, %q", res, msgs)
	}
}

func TestMarkdownLimit(t *testing.T) {
	b := &markdown{}
	b.line("## 备份日报")
	for range 500 {
		b.quote("项目 gays（backup-esh-01）成功 3 · 失败 0")
	}
	out := b.String("https://bup.example.com")
	if len(out) > wecomMaxBytes || !strings.HasSuffix(out, "> …内容过长，已截断，完整信息请[打开备份平台](https://bup.example.com)") ||
		!strings.HasPrefix(out, "## 备份日报\n> 项目") {
		t.Errorf("truncated message (%d bytes) = ...%s", len(out), out[max(0, len(out)-200):])
	}
	short := &markdown{}
	short.line("hello")
	if got := short.String(""); got != "hello" {
		t.Errorf("short message = %q", got)
	}
}
