package server

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rodericliu/backup/internal/crypto"
	"github.com/rodericliu/backup/internal/store"
)

// lockedBuffer is a log destination shared by request goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (e *testEnv) createAPIToken(c *http.Client, note string, days int) APITokenResponse {
	e.t.Helper()
	var tok APITokenResponse
	if code := do(e.t, c, "POST", e.api("/api-tokens"), createAPITokenRequest{Note: note, ExpiresInDays: days}, &tok); code != http.StatusCreated {
		e.t.Fatalf("create API token %q = %d", note, code)
	}
	return tok
}

func TestAPITokens(t *testing.T) {
	logs := &lockedBuffer{}
	e := newTestEnvLogger(t, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	admin := e.admin()
	alice, aliceClient := e.addUser(admin, "alice", store.UserRoleUser)
	_, bobClient := e.addUser(admin, "bob", store.UserRoleUser)

	for _, req := range []createAPITokenRequest{
		{Note: "", ExpiresInDays: 30},
		{Note: "   ", ExpiresInDays: 30},
		{Note: strings.Repeat("x", 201), ExpiresInDays: 30},
		{Note: "laptop", ExpiresInDays: 7},
		{Note: "laptop"},
	} {
		if code := do(t, aliceClient, "POST", e.api("/api-tokens"), req, nil); code != http.StatusBadRequest {
			t.Errorf("create %+v = %d, want 400", req, code)
		}
	}

	a := e.createAPIToken(aliceClient, " Claude Code ", 90)
	if !strings.HasPrefix(a.Token, crypto.PrefixAPI) || a.UserID != alice.ID || a.Username != "alice" || a.Note != "Claude Code" {
		t.Errorf("created token = %+v", a)
	}
	if want := e.clock.Now().AddDate(0, 0, 90); !a.ExpiresAt.Equal(want) {
		t.Errorf("expires_at = %v, want %v", a.ExpiresAt, want)
	}
	b := e.createAPIToken(bobClient, "cursor", 30)

	// The database and the logs never see the token itself.
	conn := e.storePool(t)
	var hash string
	if err := conn.QueryRow(t.Context(), "SELECT token_hash FROM api_tokens WHERE id = $1", a.ID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if hash != crypto.HashToken(a.Token) {
		t.Errorf("token_hash = %q", hash)
	}
	var leaked bool
	if err := conn.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM api_tokens t WHERE t::text LIKE '%' || $1 || '%')",
		strings.TrimPrefix(a.Token, crypto.PrefixAPI)).Scan(&leaked); err != nil || leaked {
		t.Errorf("token stored in plain text: %v %v", leaked, err)
	}

	// Users see their own tokens, administrators everyone's.
	list := func(c *http.Client) []store.APIToken {
		t.Helper()
		var tokens []store.APIToken
		if code := do(t, c, "GET", e.api("/api-tokens"), nil, &tokens); code != http.StatusOK {
			t.Fatalf("list API tokens = %d", code)
		}
		return tokens
	}
	if got := list(aliceClient); len(got) != 1 || got[0].ID != a.ID {
		t.Errorf("alice's tokens = %+v", got)
	}
	if got := list(admin); len(got) != 2 || got[0].ID != b.ID || got[0].Username != "bob" || got[1].Username != "alice" {
		t.Errorf("admin's tokens = %+v", got)
	}

	// Users cannot revoke others' tokens; administrators can.
	var errBody errorBody
	if code := do(t, aliceClient, "DELETE", e.api("/api-tokens/"+itoa(b.ID)), nil, &errBody); code != http.StatusNotFound {
		t.Errorf("alice revokes bob's token = %d %+v", code, errBody)
	}
	if got := list(bobClient); len(got) != 1 {
		t.Errorf("bob's tokens after alice's attempt = %+v", got)
	}
	if code := do(t, aliceClient, "DELETE", e.api("/api-tokens/"+itoa(a.ID)), nil, nil); code != http.StatusNoContent {
		t.Errorf("alice revokes her token = %d", code)
	}
	if code := do(t, aliceClient, "DELETE", e.api("/api-tokens/"+itoa(a.ID)), nil, nil); code != http.StatusNotFound {
		t.Errorf("revoke twice = %d", code)
	}
	if code := do(t, admin, "DELETE", e.api("/api-tokens/"+itoa(b.ID)), nil, nil); code != http.StatusNoContent {
		t.Errorf("admin revokes bob's token = %d", code)
	}
	if got := list(admin); len(got) != 0 {
		t.Errorf("tokens after revocations = %+v", got)
	}

	var audit List[store.AuditLog]
	do(t, admin, "GET", e.api("/audit-logs?action="+auditAPITokenCreate), nil, &audit)
	if audit.Total != 2 || audit.Items[0].TargetID != itoa(b.ID) || audit.Items[0].Username != "bob" || audit.Items[0].Detail["note"] != "cursor" {
		t.Errorf("create audit = %+v", audit)
	}
	do(t, admin, "GET", e.api("/audit-logs?action="+auditAPITokenDelete), nil, &audit)
	if audit.Total != 2 || audit.Items[0].Username != "admin" || audit.Items[0].Detail["owner"] != "bob" ||
		audit.Items[1].Username != "alice" || audit.Items[1].TargetID != itoa(a.ID) {
		t.Errorf("delete audit = %+v", audit)
	}

	for _, tok := range []string{a.Token, b.Token} {
		if strings.Contains(logs.String(), strings.TrimPrefix(tok, crypto.PrefixAPI)) {
			t.Errorf("token %s logged", tok)
		}
	}
}

func TestRequireAPIToken(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin()
	alice, aliceClient := e.addUser(admin, "alice", store.UserRoleUser)

	// The middleware guards the MCP endpoint (#76); mount it on a test route.
	mcp := httptest.NewTLSServer(e.srv.handle(e.srv.requireAPIToken(func(w http.ResponseWriter, r *http.Request) error {
		return writeJSON(w, http.StatusOK, currentUser(r))
	})))
	t.Cleanup(mcp.Close)
	call := func(token string) (int, *store.User) {
		t.Helper()
		var u store.User
		var header []string
		if token != "" {
			header = []string{"Authorization", "Bearer " + token}
		}
		code := do(t, mcp.Client(), "POST", mcp.URL+"/mcp", nil, &u, header...)
		return code, &u
	}

	short := e.createAPIToken(aliceClient, "short", 30)
	long := e.createAPIToken(aliceClient, "long", 365)
	revoked := e.createAPIToken(aliceClient, "revoked", 90)
	do(t, aliceClient, "DELETE", e.api("/api-tokens/"+itoa(revoked.ID)), nil, nil)

	if code, u := call(short.Token); code != http.StatusOK || u.ID != alice.ID || u.Role != store.UserRoleUser {
		t.Fatalf("valid token = %d %+v", code, u)
	}
	var tokens []store.APIToken
	do(t, aliceClient, "GET", e.api("/api-tokens"), nil, &tokens)
	for _, tok := range tokens {
		if used := tok.ID == short.ID; used != tok.LastUsedAt.Equal(e.clock.Now()) {
			t.Errorf("token %s last_used_at = %v", tok.Note, tok.LastUsedAt)
		}
	}

	for name, token := range map[string]string{
		"missing":       "",
		"agent prefix":  strings.Replace(short.Token, crypto.PrefixAPI, crypto.PrefixAgent, 1),
		"unknown":       crypto.NewToken(crypto.PrefixAPI),
		"revoked":       revoked.Token,
		"session token": crypto.NewToken(crypto.PrefixSession),
	} {
		if code, _ := call(token); code != http.StatusUnauthorized {
			t.Errorf("%s token = %d, want 401", name, code)
		}
	}

	// API tokens do not open the web API.
	if code := do(t, e.browser(), "GET", e.api("/auth/me"), nil, nil, "Authorization", "Bearer "+long.Token); code != http.StatusUnauthorized {
		t.Errorf("web API with API token = %d, want 401", code)
	}

	e.clock.Add(30*24*time.Hour + time.Second)
	if code, _ := call(short.Token); code != http.StatusUnauthorized {
		t.Errorf("expired token = %d, want 401", code)
	}
	if code, _ := call(long.Token); code != http.StatusOK {
		t.Errorf("unexpired token = %d", code)
	}

	// Sessions have expired by now; disable alice directly.
	disabled := true
	if err := e.store.SetUserAccess(t.Context(), alice.ID, store.UserAccess{Disabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if code, _ := call(long.Token); code != http.StatusUnauthorized {
		t.Errorf("token of a disabled user = %d, want 401", code)
	}
}
