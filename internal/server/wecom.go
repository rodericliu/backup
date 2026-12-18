package server

import (
	"bytes"
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/rodericliu/backup/internal/api"
	"github.com/rodericliu/backup/internal/store"
)

// A WeCom (企业微信) group robot receives a daily backup report (PRD W-1 ~
// W-4) and real-time alerts (PRD W-5). The settings are made on the web and
// stored in the settings table. The webhook URL contains the robot's key, so
// it is encrypted with the master key like the assistant API key and never
// returned to the browser. Messages are in Chinese.

const (
	settingWecom      = "wecom"
	settingWecomState = "wecom_state"

	auditWecomUpdate = "wecom_update"
	auditWecomDelete = "wecom_delete"

	defaultReportTime = "09:00"
	reportTimeLayout  = "15:04"

	maxWebhookURL = 2048
	// wecomMaxBytes is the size limit of a markdown message.
	wecomMaxBytes = 4096
	wecomTimeout  = 10 * time.Second
	// offlineAlertDelay is how long a host must be without heartbeat before
	// it is alerted, so that agent restarts do not alert.
	offlineAlertDelay = 5 * time.Minute
	// maxAlertJobs bounds the failed jobs of one alert; the rest follow a
	// minute later.
	maxAlertJobs = 20
	// maxReportFailures bounds the failures listed in a daily report.
	maxReportFailures = 30
)

// wecomAAD binds the encrypted webhook URL to its setting.
var wecomAAD = []byte("setting:" + settingWecom)

// storedWecom is the value of the wecom setting.
type storedWecom struct {
	// Sealed is the encrypted webhook URL.
	Sealed []byte `json:"sealed"`
	Hint   string `json:"hint"`
	// WebURL is the address of the web UI, linked from messages.
	WebURL string `json:"web_url"`
	Report bool   `json:"report"`
	// ReportTime is "HH:MM" in the configured timezone.
	ReportTime string    `json:"report_time"`
	Alerts     bool      `json:"alerts"`
	UpdatedAt  time.Time `json:"updated_at"`
	UpdatedBy  string    `json:"updated_by"`
}

// wecomConfig is the saved configuration with the decrypted webhook URL.
type wecomConfig struct {
	storedWecom
	// webhook is empty when it cannot be decrypted; err explains why.
	webhook string
	err     string
}

// wecomState is kept by the background task between runs, in the
// wecom_state setting.
type wecomState struct {
	// NextReport is when the next daily report is due; zero schedules it at
	// the next report time.
	NextReport time.Time `json:"next_report,omitzero"`
	// OfflineHosts and StaleProjects are the alerted problems that have not
	// recovered yet, by ID, with the time of the alert.
	OfflineHosts  map[int64]time.Time `json:"offline_hosts,omitzero"`
	StaleProjects map[int64]time.Time `json:"stale_projects,omitzero"`
	LastReportAt  time.Time           `json:"last_report_at,omitzero"`
	LastAlertAt   time.Time           `json:"last_alert_at,omitzero"`
	// LastError is the newest failure to send a message, cleared by the next
	// message sent.
	LastError   string    `json:"last_error,omitzero"`
	LastErrorAt time.Time `json:"last_error_at,omitzero"`
}

func (s *Server) loadWecom(ctx context.Context) (*wecomConfig, error) {
	var c wecomConfig
	err := s.store.Setting(ctx, settingWecom, &c.storedWecom)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	webhook, err := s.sealer.Open(c.Sealed, wecomAAD)
	if err != nil {
		c.err = "the saved webhook URL cannot be decrypted with the current master key; set it again"
	} else {
		c.webhook = string(webhook)
	}
	return &c, nil
}

func (s *Server) loadWecomState(ctx context.Context) (*wecomState, error) {
	var st wecomState
	if err := s.store.Setting(ctx, settingWecomState, &st); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return &st, nil
}

// cleanWebhook trims and checks a webhook URL entered on the web.
func cleanWebhook(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", badRequest("webhook is required")
	}
	if len(raw) > maxWebhookURL {
		return "", badRequest("webhook is longer than %d bytes", maxWebhookURL)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil ||
		strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", badRequest("webhook must be an http(s) URL, for example https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=...")
	}
	return raw, nil
}

// cleanWebURL checks the address of the web UI; it may be empty.
func cleanWebURL(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", badRequest("web_url must be an http(s) URL such as https://backup.example.com")
	}
	return raw, nil
}

// webhookHint shows the host and the last characters of the robot key.
func webhookHint(webhook string) string {
	u, err := url.Parse(webhook)
	if err != nil {
		return keyHint(webhook)
	}
	key := u.Query().Get("key")
	if key == "" {
		key = webhook
	}
	return u.Host + " key=" + keyHint(key)
}

// WecomSettings is the response of the /settings/wecom endpoints. The
// webhook URL itself is never returned.
type WecomSettings struct {
	Configured bool      `json:"configured"`
	Hint       string    `json:"hint,omitempty"`
	WebURL     string    `json:"web_url"`
	Report     bool      `json:"report"`
	ReportTime string    `json:"report_time"`
	Alerts     bool      `json:"alerts"`
	UpdatedAt  time.Time `json:"updated_at,omitzero"`
	UpdatedBy  string    `json:"updated_by,omitempty"`
	// Error explains why the saved webhook URL is not used.
	Error string `json:"error,omitempty"`
	// Timezone is the zone of ReportTime, the timezone of server.yaml.
	Timezone     string    `json:"timezone"`
	NextReport   time.Time `json:"next_report,omitzero"`
	LastReportAt time.Time `json:"last_report_at,omitzero"`
	LastAlertAt  time.Time `json:"last_alert_at,omitzero"`
	LastError    string    `json:"last_error,omitempty"`
	LastErrorAt  time.Time `json:"last_error_at,omitzero"`
}

func (s *Server) wecomSettings(ctx context.Context) (*WecomSettings, error) {
	now := s.now()
	out := &WecomSettings{ReportTime: defaultReportTime, Report: true, Alerts: true, Timezone: zoneName(s.cfg.Location, now)}
	c, err := s.loadWecom(ctx)
	if err != nil || c == nil {
		return out, err
	}
	st, err := s.loadWecomState(ctx)
	if err != nil {
		return nil, err
	}
	*out = WecomSettings{
		Configured: true, Hint: c.Hint, WebURL: c.WebURL, Report: c.Report, ReportTime: c.ReportTime, Alerts: c.Alerts,
		UpdatedAt: c.UpdatedAt, UpdatedBy: c.UpdatedBy, Error: c.err, Timezone: out.Timezone,
		LastReportAt: st.LastReportAt, LastAlertAt: st.LastAlertAt, LastError: st.LastError, LastErrorAt: st.LastErrorAt,
	}
	if c.Report {
		out.NextReport = st.NextReport
		if out.NextReport.IsZero() {
			out.NextReport = s.reportSlot(now, c.ReportTime).AddDate(0, 0, 1)
		}
	}
	return out, nil
}

func (s *Server) getWecom(w http.ResponseWriter, r *http.Request) error {
	out, err := s.wecomSettings(r.Context())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

type wecomRequest struct {
	// Webhook replaces the saved URL; empty keeps it.
	Webhook    string `json:"webhook"`
	WebURL     string `json:"web_url"`
	Report     bool   `json:"report"`
	ReportTime string `json:"report_time"`
	Alerts     bool   `json:"alerts"`
}

func (s *Server) putWecom(w http.ResponseWriter, r *http.Request) error {
	var req wecomRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	webURL, err := cleanWebURL(req.WebURL)
	if err != nil {
		return err
	}
	if req.ReportTime == "" {
		req.ReportTime = defaultReportTime
	}
	t, err := time.Parse(reportTimeLayout, req.ReportTime)
	if err != nil {
		return badRequest("report_time %q: want HH:MM", req.ReportTime)
	}
	reportTime := t.Format(reportTimeLayout)
	var webhook string
	if strings.TrimSpace(req.Webhook) != "" {
		if webhook, err = cleanWebhook(req.Webhook); err != nil {
			return err
		}
	}

	ctx := r.Context()
	s.wecomMu.Lock()
	defer s.wecomMu.Unlock()
	old, err := s.loadWecom(ctx)
	if err != nil {
		return err
	}
	if webhook == "" && (old == nil || old.webhook == "") {
		return badRequest("webhook is required")
	}
	u := currentUser(r)
	stored := storedWecom{WebURL: webURL, Report: req.Report, ReportTime: reportTime, Alerts: req.Alerts, UpdatedAt: s.now(), UpdatedBy: u.Username}
	if webhook != "" {
		stored.Sealed, stored.Hint = s.sealer.Seal([]byte(webhook), wecomAAD), webhookHint(webhook)
	} else {
		stored.Sealed, stored.Hint = old.Sealed, old.Hint
	}

	st, err := s.loadWecomState(ctx)
	if err != nil {
		return err
	}
	if old == nil || old.Report != stored.Report || old.ReportTime != stored.ReportTime {
		st.NextReport = time.Time{}
	}
	if !stored.Alerts {
		st.OfflineHosts, st.StaleProjects = nil, nil
	}
	if stored.Alerts && (old == nil || !old.Alerts) {
		// Only failures from now on are alerted.
		if err := s.store.MarkAlerted(ctx, nil, s.now()); err != nil {
			return err
		}
	}
	if err := s.store.SetSetting(ctx, settingWecom, stored); err != nil {
		return err
	}
	if err := s.store.SetSetting(ctx, settingWecomState, st); err != nil {
		return err
	}
	s.audit(r, u, auditWecomUpdate, "setting", settingWecom, map[string]any{
		"hint": stored.Hint, "webhook_changed": webhook != "", "web_url": webURL,
		"report": stored.Report, "report_time": reportTime, "alerts": stored.Alerts,
	})
	out, err := s.wecomSettings(ctx)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *Server) deleteWecom(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	s.wecomMu.Lock()
	defer s.wecomMu.Unlock()
	for _, key := range []string{settingWecom, settingWecomState} {
		if err := s.store.DeleteSetting(ctx, key); err != nil {
			return err
		}
	}
	s.audit(r, currentUser(r), auditWecomDelete, "setting", settingWecom, nil)
	out, err := s.wecomSettings(ctx)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

// WecomResult is the response of the endpoints that send a message.
type WecomResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func wecomResult(err error) WecomResult {
	if err != nil {
		return WecomResult{Error: err.Error()}
	}
	return WecomResult{OK: true}
}

type wecomTestRequest struct {
	// Webhook is tested instead of the saved URL when set.
	Webhook string `json:"webhook"`
	WebURL  string `json:"web_url"`
}

// testWecom sends a test message (PRD W-4) to the entered webhook URL, or
// else the saved one.
func (s *Server) testWecom(w http.ResponseWriter, r *http.Request) error {
	var req wecomTestRequest
	if r.ContentLength != 0 {
		if err := readJSON(r, &req); err != nil {
			return err
		}
	}
	webURL, err := cleanWebURL(req.WebURL)
	if err != nil {
		return err
	}
	var webhook string
	if strings.TrimSpace(req.Webhook) != "" {
		if webhook, err = cleanWebhook(req.Webhook); err != nil {
			return err
		}
	} else {
		c, err := s.loadWecom(r.Context())
		if err != nil {
			return err
		}
		if c == nil || c.webhook == "" {
			return badRequest("no webhook URL to test")
		}
		webhook, webURL = c.webhook, cmp.Or(webURL, c.WebURL)
	}
	b := &markdown{}
	b.line("**备份平台测试消息**")
	b.quote("企业微信机器人配置正确，日报和告警会发送到这个群。")
	b.quote("操作人：%s · %s", currentUser(r).Username, s.longTime(s.now()))
	return writeJSON(w, http.StatusOK, wecomResult(s.sendWecom(r.Context(), webhook, b.String(webURL))))
}

// sendWecomReport sends a daily report of the last 24 hours now.
func (s *Server) sendWecomReport(w http.ResponseWriter, r *http.Request) error {
	c, err := s.loadWecom(r.Context())
	if err != nil {
		return err
	}
	if c == nil || c.webhook == "" {
		return badRequest("set the webhook URL first")
	}
	now := s.now()
	content, err := s.dailyReport(r.Context(), c.WebURL, now.Add(-24*time.Hour), now)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, wecomResult(s.sendWecom(r.Context(), c.webhook, content)))
}

// sendWecom posts a markdown message to a robot webhook.
func (s *Server) sendWecom(ctx context.Context, webhook, content string) error {
	body, err := json.Marshal(map[string]any{"msgtype": "markdown", "markdown": map[string]string{"content": content}})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, wecomTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhook, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid webhook URL")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.wecomHTTP.Do(req)
	if err != nil {
		// The error would show the URL, which contains the robot key.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return fmt.Errorf("send to WeCom: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("WeCom answered HTTP %d", resp.StatusCode)
	}
	var res struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(b, &res); err != nil {
		return fmt.Errorf("WeCom answered %q", truncate(string(b), 200))
	}
	if res.ErrCode != 0 {
		return fmt.Errorf("WeCom error %d: %s", res.ErrCode, truncate(res.ErrMsg, 300))
	}
	return nil
}

// notifyWecom is a background task: it sends the daily report when due and
// the alerts of new problems and recoveries.
func (s *Server) notifyWecom(ctx context.Context) error {
	s.wecomMu.Lock()
	defer s.wecomMu.Unlock()
	c, err := s.loadWecom(ctx)
	if err != nil || c == nil || (!c.Report && !c.Alerts) {
		return err
	}
	if c.err != "" {
		return errors.New("WeCom: " + c.err)
	}
	st, err := s.loadWecomState(ctx)
	if err != nil {
		return err
	}
	before := *st
	now := s.now()
	var errs []error
	if c.Report {
		errs = append(errs, s.reportIfDue(ctx, c, st, now))
	}
	if c.Alerts {
		errs = append(errs, s.alert(ctx, c, st, now))
	}
	sendErr := errors.Join(errs...)
	if sendErr != nil {
		st.LastError, st.LastErrorAt = sendErr.Error(), now
	} else if st.LastReportAt != before.LastReportAt || st.LastAlertAt != before.LastAlertAt {
		st.LastError, st.LastErrorAt = "", time.Time{}
	}
	return errors.Join(sendErr, s.store.SetSetting(ctx, settingWecomState, st))
}

// reportSlot returns the newest daily report time at or before now.
func (s *Server) reportSlot(now time.Time, reportTime string) time.Time {
	t, err := time.Parse(reportTimeLayout, reportTime)
	if err != nil {
		t, _ = time.Parse(reportTimeLayout, defaultReportTime)
	}
	l := now.In(s.cfg.Location)
	slot := time.Date(l.Year(), l.Month(), l.Day(), t.Hour(), t.Minute(), 0, 0, s.cfg.Location)
	if slot.After(now) {
		slot = slot.AddDate(0, 0, -1)
	}
	return slot
}

// reportIfDue sends the daily report of the 24 hours before the report time
// once that time has come. A server that was down at the report time sends
// the newest missed report only.
func (s *Server) reportIfDue(ctx context.Context, c *wecomConfig, st *wecomState, now time.Time) error {
	slot := s.reportSlot(now, c.ReportTime)
	if st.NextReport.IsZero() {
		st.NextReport = slot.AddDate(0, 0, 1)
		return nil
	}
	if now.Before(st.NextReport) {
		return nil
	}
	content, err := s.dailyReport(ctx, c.WebURL, slot.AddDate(0, 0, -1), slot)
	if err != nil {
		return err
	}
	if err := s.sendWecom(ctx, c.webhook, content); err != nil {
		return fmt.Errorf("daily report: %w", err)
	}
	st.NextReport, st.LastReportAt = slot.AddDate(0, 0, 1), now
	return nil
}

// dailyReport renders the report of the jobs that finished in [from, to)
// (PRD W-2).
func (s *Server) dailyReport(ctx context.Context, webURL string, from, to time.Time) (string, error) {
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return "", err
	}
	stats, err := s.store.Stats(ctx, from, to)
	if err != nil {
		return "", err
	}
	counts, err := s.store.JobCounts(ctx, store.JobFilter{FinishedFrom: from, FinishedTo: to})
	if err != nil {
		return "", err
	}
	failures, failedTotal, err := s.store.Jobs(ctx, store.JobFilter{
		Statuses: []api.JobStatus{api.StatusFailed}, FinishedFrom: from, FinishedTo: to, Page: store.Page{Limit: maxReportFailures},
	})
	if err != nil {
		return "", err
	}
	names := make(map[int64]string, len(hosts))
	for _, h := range hosts {
		names[h.ID] = h.Name
	}
	projects, err := s.projectHealth(ctx, names, to)
	if err != nil {
		return "", err
	}

	b := &markdown{}
	b.line("## 备份日报")
	b.line("统计周期：%s ~ %s", s.longTime(from), s.longTime(to))
	failed := fmt.Sprint(stats.Failed)
	if stats.Failed > 0 {
		failed = warn(failed)
	}
	b.line("成功 **%d** · 失败 **%s** · 跳过 %d · 备份量 %s", stats.Success+stats.Warning, failed, stats.Skipped, sizeText(stats.Bytes))

	b.line("")
	b.line("**主机**")
	for i := range hosts {
		h := &hosts[i]
		if !h.RevokedAt.IsZero() {
			continue
		}
		v := s.hostView(h)
		parts := []string{h.Name + " " + hostStatusText(v)}
		for _, d := range h.Metrics.Disks {
			parts = append(parts, diskText(d))
		}
		b.quote("%s", strings.Join(parts, " · "))
	}

	type projectCount struct{ success, failed, skipped int }
	byProject := make(map[int64]*projectCount)
	for _, c := range counts {
		pc := byProject[c.ProjectID]
		if pc == nil {
			pc = &projectCount{}
			byProject[c.ProjectID] = pc
		}
		switch {
		case c.Status.Succeeded():
			pc.success += c.Count
		case c.Status == api.StatusFailed || c.Status == api.StatusCanceled:
			pc.failed += c.Count
		case c.Status == api.StatusSkipped:
			pc.skipped += c.Count
		}
	}
	b.line("")
	b.line("**项目**")
	for _, p := range projects {
		pc := byProject[p.ID]
		if pc == nil {
			pc = &projectCount{}
		}
		if !p.Enabled && *pc == (projectCount{}) {
			continue
		}
		failed := fmt.Sprint(pc.failed)
		if pc.failed > 0 {
			failed = warn(failed)
		}
		line := fmt.Sprintf("%s（%s）成功 %d · 失败 %s · 跳过 %d · 最近成功 %s",
			p.Name, p.HostName, pc.success, failed, pc.skipped, s.shortTime(newest(p.LastFull, p.LastIncr)))
		if p.Stale {
			line += " " + warn("长时间无成功备份")
		}
		b.quote("%s", line)
	}

	if failedTotal > 0 {
		b.line("")
		b.line("**失败明细**（%d）", failedTotal)
		for i := range failures {
			j := &failures[i]
			b.quote("%s %s %s · %s%s", s.shortTime(j.FinishedAt), j.Project, jobTypeText(j.Type), failureText(j), jobLink(webURL, j.ID))
		}
		if failedTotal > len(failures) {
			b.quote("另有 %d 条未列出", failedTotal-len(failures))
		}
	}
	return b.String(webURL), nil
}

// alert sends the new failures and the hosts and projects that went bad or
// recovered since the last run, in one message (PRD W-5).
func (s *Server) alert(ctx context.Context, c *wecomConfig, st *wecomState, now time.Time) error {
	jobs, err := s.store.UnalertedFailures(ctx, maxAlertJobs)
	if err != nil {
		return err
	}
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return err
	}
	names := make(map[int64]string, len(hosts))
	// Projects of paused or revoked hosts are not expected to back up.
	paused := make(map[int64]bool)
	for _, h := range hosts {
		names[h.ID] = h.Name
		if h.Paused || !h.RevokedAt.IsZero() {
			paused[h.ID] = true
		}
	}

	offline := copyTimes(st.OfflineHosts)
	var down, up []string
	for i := range hosts {
		h := &hosts[i]
		alerted := !offline[h.ID].IsZero()
		switch {
		case !h.RevokedAt.IsZero() || h.LastHeartbeatAt.IsZero():
			delete(offline, h.ID)
		case now.Sub(h.LastHeartbeatAt) > max(s.cfg.Agent.HeartbeatTimeout.Std(), offlineAlertDelay):
			if !alerted {
				offline[h.ID] = now
				down = append(down, fmt.Sprintf("%s 最后心跳 %s", h.Name, s.shortTime(h.LastHeartbeatAt)))
			}
		case s.hostView(h).Status == HostOnline && alerted:
			delete(offline, h.ID)
			up = append(up, h.Name)
		}
	}
	for id := range offline {
		if _, ok := names[id]; !ok {
			delete(offline, id)
		}
	}

	health, err := s.projectHealth(ctx, names, now)
	if err != nil {
		return err
	}
	stale := copyTimes(st.StaleProjects)
	seen := make(map[int64]bool, len(health))
	var bad, good []string
	for _, p := range health {
		alerted := !stale[p.ID].IsZero()
		if !p.Enabled {
			continue
		}
		seen[p.ID] = true
		last := newest(p.LastFull, p.LastIncr)
		switch {
		case p.Stale && !alerted && !paused[p.HostID]:
			stale[p.ID] = now
			bad = append(bad, fmt.Sprintf("%s（%s）最近成功 %s", p.Name, p.HostName, s.shortTime(last)))
		case !p.Stale && alerted:
			delete(stale, p.ID)
			good = append(good, fmt.Sprintf("%s（%s）最近成功 %s", p.Name, p.HostName, s.shortTime(last)))
		}
	}
	for id := range stale {
		if !seen[id] {
			delete(stale, id)
		}
	}

	if len(jobs) == 0 && len(down) == 0 && len(up) == 0 && len(bad) == 0 && len(good) == 0 {
		st.OfflineHosts, st.StaleProjects = offline, stale
		return nil
	}
	// build renders the first n failed jobs and the other events.
	build := func(n int) *markdown {
		b := &markdown{}
		if n > 0 || len(down) > 0 || len(bad) > 0 {
			b.line("## %s", warn("备份告警"))
		} else {
			b.line("## %s", info("备份恢复通知"))
		}
		section := func(title string, lines []string) {
			if len(lines) == 0 {
				return
			}
			b.line("**%s**", title)
			for _, l := range lines {
				b.quote("%s", l)
			}
		}
		if n > 0 {
			b.line("**任务失败**")
			for i := range jobs[:n] {
				j := &jobs[i]
				b.quote("%s（%s）%s · 计划 %s", j.Project, names[j.HostID], jobTypeText(j.Type), s.shortTime(j.ScheduledAt))
				b.quote("%s%s", failureText(j), jobLink(c.WebURL, j.ID))
			}
		}
		section("主机离线", down)
		section("项目超过 2 个全量周期无成功备份", bad)
		section("主机恢复在线", up)
		section("项目已恢复备份", good)
		return b
	}
	// Failed jobs that do not fit follow in the next message.
	n := len(jobs)
	b := build(n)
	for n > 1 && !b.fits(c.WebURL) {
		n--
		b = build(n)
	}
	jobs = jobs[:n]
	if err := s.sendWecom(ctx, c.webhook, b.String(c.WebURL)); err != nil {
		return fmt.Errorf("alert: %w", err)
	}
	ids := make([]uuid.UUID, len(jobs))
	for i := range jobs {
		ids[i] = jobs[i].ID
	}
	if len(ids) > 0 {
		if err := s.store.MarkAlerted(ctx, ids, now); err != nil {
			return err
		}
	}
	st.OfflineHosts, st.StaleProjects, st.LastAlertAt = offline, stale, now
	return nil
}

// copyTimes copies m, or returns an empty map for nil.
func copyTimes(m map[int64]time.Time) map[int64]time.Time {
	out := make(map[int64]time.Time, len(m))
	maps.Copy(out, m)
	return out
}

func newest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// shortTime formats a time of the last days in the configured timezone.
func (s *Server) shortTime(t time.Time) string {
	if t.IsZero() {
		return "无"
	}
	return t.In(s.cfg.Location).Format("01-02 15:04")
}

func (s *Server) longTime(t time.Time) string {
	return t.In(s.cfg.Location).Format("2006-01-02 15:04")
}

func warn(s string) string { return `<font color="warning">` + s + `</font>` }

func info(s string) string { return `<font color="info">` + s + `</font>` }

func hostStatusText(v HostView) string {
	switch v.Status {
	case HostOnline:
		if v.Paused {
			return info("在线") + "（已暂停调度）"
		}
		return info("在线")
	case HostOffline:
		return warn("离线")
	case HostNever:
		return "未连接"
	}
	return v.Status
}

func diskText(d api.DiskUsage) string {
	name := "数据盘 " + d.Path
	if d.Role == "backup" {
		name = "备份盘"
	}
	if d.Total <= 0 {
		return name + " 未知"
	}
	ratio := float64(d.Total-d.Free) / float64(d.Total)
	pct := fmt.Sprintf("%.0f%%", ratio*100)
	if ratio > diskAlertRatio {
		pct = warn(pct)
	}
	return name + " " + pct
}

func jobTypeText(t api.JobType) string {
	if t == api.JobFull {
		return "全量"
	}
	return "增量"
}

// errorCodeText names the failure codes (PRD 6.4.5).
var errorCodeText = map[api.ErrorCode]string{
	api.ErrContainerNotRunning: "容器未运行",
	api.ErrReplicationBroken:   "复制中断",
	api.ErrReplicationLag:      "复制延迟超阈值",
	api.ErrDiskInsufficient:    "磁盘空间不足",
	api.ErrMySQLAuthFailed:     "MySQL 认证失败",
	api.ErrXtrabackup:          "xtrabackup 失败",
	api.ErrCompress:            "压缩或写文件失败",
	api.ErrTimeout:             "超时",
	api.ErrNoBase:              "无可用基准",
	api.ErrInterrupted:         "中断",
	api.ErrCanceled:            "已取消",
	api.ErrSuperseded:          "被新任务覆盖",
}

// maxReasonRunes bounds the error message shown with a failure.
const maxReasonRunes = 120

// failureText is the reason of a failed job: its code and the start of its
// error message, without credentials or markdown.
func failureText(j *store.Job) string {
	reason := errorCodeText[j.ErrorCode]
	if reason == "" {
		reason = cmp.Or(string(j.ErrorCode), "未知原因")
	}
	msg := redact(strings.Join(strings.Fields(plainText.Replace(j.ErrorMessage)), " "))
	if msg == "" {
		return reason
	}
	if utf8.RuneCountInString(msg) > maxReasonRunes {
		msg = string([]rune(msg)[:maxReasonRunes]) + "…"
	}
	return reason + "：" + msg
}

// plainText keeps text from the hosts from being read as markdown or tags.
var plainText = strings.NewReplacer("<", "‹", ">", "›", "`", "'", "*", "·", "[", "(", "]", ")", "#", "＃")

func jobLink(webURL string, id uuid.UUID) string {
	if webURL == "" {
		return ""
	}
	return " [详情](" + webURL + "/jobs?id=" + id.String() + ")"
}

// markdown builds a message within the size limit of WeCom.
type markdown struct{ lines []string }

func (b *markdown) line(format string, args ...any) {
	b.lines = append(b.lines, fmt.Sprintf(format, args...))
}

func (b *markdown) quote(format string, args ...any) {
	b.lines = append(b.lines, "> "+fmt.Sprintf(format, args...))
}

func (b *markdown) join(lines []string, tail string) string {
	lines = slices.Clone(lines)
	if tail != "" {
		lines = append(lines, "", tail)
	}
	return strings.Join(lines, "\n")
}

func footer(webURL string) string {
	if webURL == "" {
		return ""
	}
	return "[打开备份平台](" + webURL + ")"
}

// fits reports whether the message fits without truncation.
func (b *markdown) fits(webURL string) bool {
	return len(b.join(b.lines, footer(webURL))) <= wecomMaxBytes
}

// String joins the lines and a link to the web UI. Lines at the end are
// dropped when the message would be too long.
func (b *markdown) String(webURL string) string {
	if b.fits(webURL) {
		return b.join(b.lines, footer(webURL))
	}
	cut := "> …内容过长，已截断"
	if webURL != "" {
		cut = "> …内容过长，已截断，完整信息请[打开备份平台](" + webURL + ")"
	}
	n := len(b.lines)
	for n > 0 && len(b.join(b.lines[:n], cut)) > wecomMaxBytes {
		n--
	}
	return b.join(b.lines[:n], cut)
}
