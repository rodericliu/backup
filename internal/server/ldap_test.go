package server

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rodericliu/backup/internal/api"
	"github.com/rodericliu/backup/internal/ldapauth"
	"github.com/rodericliu/backup/internal/server/config"
	"github.com/rodericliu/backup/internal/store"
)

// fakeDirectory accepts the passwords in users, keyed by lower-case
// sAMAccountName; DOMAIN\ prefixes and case are ignored like AD does.
type fakeDirectory struct {
	mu    sync.Mutex
	users map[string]fakeADUser
	err   error
	calls int
}

type fakeADUser struct {
	password string
	user     ldapauth.User
}

func (f *fakeDirectory) Authenticate(username, password string) (*ldapauth.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	name := strings.ToLower(username[strings.LastIndex(username, `\`)+1:])
	u, ok := f.users[name]
	if !ok || password == "" || u.password != password {
		return nil, ldapauth.ErrInvalidCredentials
	}
	return &u.user, nil
}

func (f *fakeDirectory) set(name string, u fakeADUser) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users[name] = u
}

func adUser(sam, display string) fakeADUser {
	return fakeADUser{password: "ad-password", user: ldapauth.User{
		DN: "CN=" + display + ",CN=Users,DC=corp,DC=example,DC=com", SAMAccountName: sam, DisplayName: display,
		Email: strings.ToLower(sam) + "@corp.example.com",
	}}
}

func (e *testEnv) enableDirectory() *fakeDirectory {
	f := &fakeDirectory{users: map[string]fakeADUser{}}
	e.srv.dir = f
	return f
}

func TestAuthConfig(t *testing.T) {
	e := newTestEnv(t)
	var cfg AuthConfig
	if code := do(t, e.browser(), "GET", e.api("/auth/config"), nil, &cfg); code != http.StatusOK || cfg.LDAP {
		t.Errorf("auth config = %d %+v", code, cfg)
	}
	e.enableDirectory()
	if do(t, e.browser(), "GET", e.api("/auth/config"), nil, &cfg); !cfg.LDAP {
		t.Errorf("auth config with LDAP = %+v", cfg)
	}
}

func TestDirectoryLogin(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin()
	dir := e.enableDirectory()
	dir.set("jdoe", adUser("JDoe", "John Doe"))

	// The first login creates a read-only directory user.
	c := e.browser()
	var u store.User
	if code := do(t, c, "POST", e.api("/auth/login"), loginRequest{`CORP\JDoe`, "ad-password"}, &u); code != http.StatusOK {
		t.Fatalf("first AD login = %d", code)
	}
	if u.Username != "jdoe" || u.Role != store.UserRoleUser || u.Source != store.SourceLDAP || u.DisplayName != "John Doe" ||
		u.Email != "jdoe@corp.example.com" || u.LDAPDN == "" || u.MustChangePassword {
		t.Errorf("created user = %+v", u)
	}
	var me store.User
	if code := do(t, c, "GET", e.api("/auth/me"), nil, &me); code != http.StatusOK || me.ID != u.ID {
		t.Errorf("me = %d %+v", code, me)
	}
	if code := do(t, c, "GET", e.api("/users"), nil, nil); code != http.StatusForbidden {
		t.Errorf("directory user lists users = %d", code)
	}
	var errBody errorBody
	if code := do(t, c, "POST", e.api("/auth/password"), changePasswordRequest{"ad-password", "new-password-1"}, &errBody); code != http.StatusForbidden ||
		errBody.Error.Code != "DIRECTORY_USER" {
		t.Errorf("directory user changes password = %d %+v", code, errBody)
	}

	// Later logins update the attributes from AD and reuse the user.
	changed := adUser("jdoe", "John Q. Doe")
	changed.user.Email = "john.doe@corp.example.com"
	dir.set("jdoe", changed)
	if code := do(t, e.browser(), "POST", e.api("/auth/login"), loginRequest{"jdoe", "ad-password"}, &u); code != http.StatusOK {
		t.Fatalf("second AD login = %d", code)
	}
	if u.ID != me.ID || u.DisplayName != "John Q. Doe" || u.Email != "john.doe@corp.example.com" {
		t.Errorf("synced user = %+v", u)
	}
	users, err := e.store.Users(t.Context())
	if err != nil || len(users) != 2 {
		t.Errorf("users = %+v %v", users, err)
	}

	// A promotion applies to the directory user's session at once.
	role := store.UserRoleAdmin
	if code := do(t, admin, "PATCH", e.api("/users/"+itoa(u.ID)), updateUserRequest{Role: &role}, nil); code != http.StatusOK {
		t.Fatalf("promote = %d", code)
	}
	if code := do(t, c, "GET", e.api("/users"), nil, nil); code != http.StatusOK {
		t.Errorf("promoted directory user lists users = %d", code)
	}

	// Audit: one automatic creation, logins with their source.
	var logs List[store.AuditLog]
	do(t, admin, "GET", e.api("/audit-logs?action="+auditUserCreate), nil, &logs)
	if logs.Total != 1 || logs.Items[0].Detail["source"] != store.SourceLDAP || logs.Items[0].Username != "jdoe" {
		t.Errorf("user_create entries = %+v", logs)
	}
	do(t, admin, "GET", e.api("/audit-logs?action="+auditLogin), nil, &logs)
	if logs.Total != 3 || logs.Items[0].Detail["source"] != store.SourceLDAP || logs.Items[2].Detail["source"] != store.SourceLocal {
		t.Errorf("login entries = %+v", logs)
	}
}

func TestDirectoryLoginRefused(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin()
	dir := e.enableDirectory()

	login := func(username, password string) (int, errorBody) {
		var body errorBody
		code := do(t, e.browser(), "POST", e.api("/auth/login"), loginRequest{username, password}, &body)
		return code, body
	}

	// A domain account named like a local account cannot take it over,
	// whatever the spelling.
	dir.set("admin", adUser("Admin", "Domain Admin"))
	for _, name := range []string{"Admin", `CORP\admin`} {
		if code, body := login(name, "ad-password"); code != http.StatusUnauthorized || body.Error.Code != "INVALID_CREDENTIALS" {
			t.Errorf("AD login as %s = %d %+v", name, code, body)
		}
	}
	// The local administrator still signs in with the local password only.
	if code, _ := login("admin", "ad-password"); code != http.StatusUnauthorized {
		t.Errorf("local admin with the AD password = %d", code)
	}
	calls := dir.calls
	if code, _ := login("admin", "admin-password-1"); code != http.StatusOK {
		t.Errorf("local admin = %d", code)
	}
	if dir.calls != calls {
		t.Error("a local login asked AD")
	}

	// Wrong and empty passwords, unknown users. Each group stays below the
	// per-IP rate limit.
	e.clock.Add(loginWindow)
	dir.set("jdoe", adUser("jdoe", "John Doe"))
	for _, tc := range [][2]string{{"jdoe", "wrong"}, {"jdoe", ""}, {"nobody", "ad-password"}} {
		if code, body := login(tc[0], tc[1]); code != http.StatusUnauthorized || body.Error.Code != "INVALID_CREDENTIALS" {
			t.Errorf("login %q/%q = %d %+v", tc[0], tc[1], code, body)
		}
	}

	// A user disabled on the platform is refused although AD accepts it.
	e.clock.Add(loginWindow)
	var u store.User
	if code := do(t, e.browser(), "POST", e.api("/auth/login"), loginRequest{"jdoe", "ad-password"}, &u); code != http.StatusOK {
		t.Fatalf("AD login = %d", code)
	}
	disabled := true
	do(t, admin, "PATCH", e.api("/users/"+itoa(u.ID)), updateUserRequest{Disabled: &disabled}, nil)
	for _, name := range []string{"jdoe", `CORP\JDOE`} {
		if code, _ := login(name, "ad-password"); code != http.StatusUnauthorized {
			t.Errorf("disabled user %s = %d", name, code)
		}
	}
	// Directory users have no password here to reset.
	if code := do(t, admin, "POST", e.api("/users/"+itoa(u.ID)+"/password"), resetPasswordRequest{"temporary-password"}, nil); code != http.StatusForbidden {
		t.Errorf("reset directory password = %d", code)
	}
}

func TestDirectoryUnavailable(t *testing.T) {
	e := newTestEnv(t)
	e.admin()
	dir := e.enableDirectory()
	dir.err = errors.New("ldap: connect to dc01:389: i/o timeout")

	var body errorBody
	if code := do(t, e.browser(), "POST", e.api("/auth/login"), loginRequest{"jdoe", "ad-password"}, &body); code != http.StatusServiceUnavailable ||
		body.Error.Code != "DIRECTORY_UNAVAILABLE" {
		t.Errorf("AD unavailable = %d %+v", code, body)
	}
	// Outages do not count as failed logins.
	for range maxLoginFailures {
		do(t, e.browser(), "POST", e.api("/auth/login"), loginRequest{"jdoe", "ad-password"}, nil)
	}
	if code := do(t, e.browser(), "POST", e.api("/auth/login"), loginRequest{"jdoe", "ad-password"}, nil); code != http.StatusServiceUnavailable {
		t.Errorf("after %d outages = %d", maxLoginFailures, code)
	}
	if code := do(t, e.browser(), "POST", e.api("/auth/login"), loginRequest{"admin", "admin-password-1"}, nil); code != http.StatusOK {
		t.Errorf("local login while AD is down = %d", code)
	}
}

func TestDirectoryRateLimit(t *testing.T) {
	e := newTestEnv(t)
	dir := e.enableDirectory()
	dir.set("jdoe", adUser("jdoe", "John Doe"))
	for range maxLoginFailures {
		do(t, e.browser(), "POST", e.api("/auth/login"), loginRequest{"jdoe", "wrong"}, nil)
	}
	calls := dir.calls
	if code := do(t, e.browser(), "POST", e.api("/auth/login"), loginRequest{"jdoe", "ad-password"}, nil); code != http.StatusTooManyRequests {
		t.Errorf("after %d failures = %d", maxLoginFailures, code)
	}
	if dir.calls != calls {
		t.Error("a blocked login asked AD, risking an AD lockout")
	}
	e.clock.Add(loginWindow)
	if code := do(t, e.browser(), "POST", e.api("/auth/login"), loginRequest{"jdoe", "ad-password"}, nil); code != http.StatusOK {
		t.Errorf("after the window = %d", code)
	}
}

func TestNewDirectory(t *testing.T) {
	if d, w, err := NewDirectory(&config.LDAPConfig{}); d != nil || w != nil || err != nil {
		t.Errorf("disabled = %v %v %v", d, w, err)
	}
	dir := t.TempDir()
	pw := filepath.Join(dir, "ldap.password")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := config.LDAPConfig{
		Enabled: true, Host: "dc01.corp.example.com", Encryption: "start_tls", VerifyCertificates: true,
		BindDN: "CN=LDAP Bind,CN=Users,DC=corp,DC=example,DC=com", BindPasswordFile: pw,
		BaseDN: "DC=corp,DC=example,DC=com", Timeout: api.Duration(10 * time.Second),
	}
	for _, tc := range []struct {
		name   string
		mutate func(*config.LDAPConfig)
		warn   string
		err    bool
	}{
		{name: "start_tls", mutate: func(*config.LDAPConfig) {}},
		{name: "plain", mutate: func(c *config.LDAPConfig) { c.Encryption = "plain"; c.Host = "10.60.1.248" }, warn: "cleartext"},
		{name: "IP with TLS", mutate: func(c *config.LDAPConfig) { c.Host = "10.60.1.248" }, warn: "IP address"},
		{name: "no verification", mutate: func(c *config.LDAPConfig) { c.VerifyCertificates = false }, warn: "not authenticated"},
		{name: "no password", mutate: func(c *config.LDAPConfig) { c.BindPasswordFile = "" }, err: true},
		{name: "missing CA", mutate: func(c *config.LDAPConfig) { c.CACertFile = filepath.Join(dir, "missing.crt") }, err: true},
		{name: "bad CA", mutate: func(c *config.LDAPConfig) { c.CACertFile = pw }, err: true},
		{name: "bad filter", mutate: func(c *config.LDAPConfig) { c.ExtraFilter = "(x" }, err: true},
	} {
		c := base
		tc.mutate(&c)
		d, warnings, err := NewDirectory(&c)
		switch {
		case tc.err && err == nil:
			t.Errorf("%s: no error", tc.name)
		case !tc.err && (err != nil || d == nil):
			t.Errorf("%s: %v", tc.name, err)
		case tc.warn == "" && len(warnings) > 0:
			t.Errorf("%s: warnings %q", tc.name, warnings)
		case tc.warn != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], tc.warn)):
			t.Errorf("%s: warnings %q, want %q", tc.name, warnings, tc.warn)
		}
	}
}
