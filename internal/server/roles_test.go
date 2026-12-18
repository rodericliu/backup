package server

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	_ "github.com/golang-migrate/migrate/v4/source/file"

	"github.com/rodericliu/backup/internal/crypto"
	"github.com/rodericliu/backup/internal/store"
)

// addUser creates a local user with role through the API, changes its
// initial password and returns it with a signed-in client.
func (e *testEnv) addUser(admin *http.Client, username, role string) (*store.User, *http.Client) {
	e.t.Helper()
	var u store.User
	if code := do(e.t, admin, "POST", e.api("/users"), createUserRequest{Username: username, Password: "initial-password", Role: role}, &u); code != http.StatusCreated {
		e.t.Fatalf("create %s = %d", username, code)
	}
	c := e.login(username, "initial-password")
	if code := do(e.t, c, "POST", e.api("/auth/password"), changePasswordRequest{"initial-password", "changed-password"}, nil); code != http.StatusNoContent {
		e.t.Fatalf("%s change password = %d", username, code)
	}
	return &u, c
}

func TestAdminRoutes(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin()
	_, user := e.addUser(admin, "reader", store.UserRoleUser)

	// Every route that changes the platform or exposes users, audit logs,
	// registration tokens, the assistant key or the WeCom webhook.
	routes := []string{
		"GET /users",
		"POST /users",
		"PATCH /users/{id}",
		"POST /users/{id}/password",
		"GET /audit-logs",
		"PATCH /hosts/{id}",
		"POST /hosts/{id}/revoke",
		"POST /hosts/{id}/rescan",
		"GET /register-tokens",
		"POST /register-tokens",
		"DELETE /register-tokens/{id}",
		"GET /project-templates",
		"POST /projects",
		"POST /projects/recommend-offset",
		"POST /projects/test-connection",
		"PUT /projects/{id}",
		"PATCH /projects/{id}",
		"DELETE /projects/{id}",
		"POST /projects/{id}/run",
		"POST /jobs/{id}/cancel",
		"POST /jobs/{id}/log/request",
		"GET /commands/{id}",
		"GET /settings/assistant",
		"PUT /settings/assistant",
		"DELETE /settings/assistant",
		"POST /settings/assistant/test",
		"GET /settings/wecom",
		"PUT /settings/wecom",
		"DELETE /settings/wecom",
		"POST /settings/wecom/test",
		"POST /settings/wecom/report",
	}
	if got, want := slices.Sorted(slices.Values(e.srv.adminRoutes)), slices.Sorted(slices.Values(routes)); !slices.Equal(got, want) {
		t.Errorf("admin routes = %q\nwant %q", got, want)
	}
	for _, route := range routes {
		t.Run(route, func(t *testing.T) {
			method, path, _ := strings.Cut(route, " ")
			path = strings.ReplaceAll(path, "{id}", "1")
			var body any
			if method != "GET" && method != "DELETE" {
				body = map[string]any{}
			}
			var errBody errorBody
			if code := do(t, user, method, e.api(path), body, &errBody); code != http.StatusForbidden || errBody.Error.Code != "FORBIDDEN" {
				t.Errorf("user = %d %+v, want 403 FORBIDDEN", code, errBody)
			}
			if code := do(t, admin, method, e.api(path), body, nil); code == http.StatusForbidden {
				t.Errorf("admin = %d", code)
			}
		})
	}

	// Users read everything else.
	for _, path := range []string{"/auth/me", "/info", "/hosts", "/projects", "/jobs", "/dashboard", "/assistant/config"} {
		if code := do(t, user, "GET", e.api(path), nil, nil); code != http.StatusOK {
			t.Errorf("user GET %s = %d", path, code)
		}
	}
}

func TestUserRoles(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin()
	var me store.User
	if do(t, admin, "GET", e.api("/auth/me"), nil, &me); me.Role != store.UserRoleAdmin || me.Source != store.SourceLocal {
		t.Fatalf("bootstrap admin = %+v", me)
	}

	if code := do(t, admin, "POST", e.api("/users"), createUserRequest{Username: "x", Password: "initial-password", Role: "root"}, nil); code != http.StatusBadRequest {
		t.Errorf("unknown role = %d", code)
	}
	var plain store.User
	do(t, admin, "POST", e.api("/users"), createUserRequest{Username: "plain", Password: "initial-password"}, &plain)
	if plain.Role != store.UserRoleUser || plain.Source != store.SourceLocal {
		t.Errorf("default role = %+v", plain)
	}

	bob, bobClient := e.addUser(admin, "bob", store.UserRoleUser)
	if code := do(t, bobClient, "GET", e.api("/users"), nil, nil); code != http.StatusForbidden {
		t.Errorf("user lists users = %d", code)
	}

	// Role changes apply to existing sessions at once.
	setRole := func(c *http.Client, id int64, role string) int {
		return do(t, c, "PATCH", e.api("/users/"+itoa(id)), updateUserRequest{Role: &role}, nil)
	}
	if code := setRole(admin, bob.ID, store.UserRoleAdmin); code != http.StatusOK {
		t.Fatalf("promote bob = %d", code)
	}
	var bobMe store.User
	if do(t, bobClient, "GET", e.api("/auth/me"), nil, &bobMe); bobMe.Role != store.UserRoleAdmin {
		t.Errorf("promoted bob me = %+v", bobMe)
	}
	if code := do(t, bobClient, "GET", e.api("/users"), nil, nil); code != http.StatusOK {
		t.Errorf("promoted bob lists users = %d", code)
	}
	if code := setRole(admin, bob.ID, store.UserRoleUser); code != http.StatusOK {
		t.Fatalf("demote bob = %d", code)
	}
	if code := do(t, bobClient, "GET", e.api("/users"), nil, nil); code != http.StatusForbidden {
		t.Errorf("demoted bob lists users = %d", code)
	}

	// Nobody demotes or disables themselves.
	if code := setRole(admin, me.ID, store.UserRoleUser); code != http.StatusBadRequest {
		t.Errorf("demote self = %d", code)
	}
	disabled := true
	if code := do(t, admin, "PATCH", e.api("/users/"+itoa(me.ID)), updateUserRequest{Disabled: &disabled}, nil); code != http.StatusBadRequest {
		t.Errorf("disable self = %d", code)
	}
	if code := setRole(admin, me.ID, store.UserRoleAdmin); code != http.StatusOK {
		t.Errorf("keep own role = %d", code)
	}
	if code := setRole(admin, 999, store.UserRoleAdmin); code != http.StatusNotFound {
		t.Errorf("unknown user = %d", code)
	}

	var logs List[store.AuditLog]
	do(t, admin, "GET", e.api("/audit-logs?action="+auditUserRoleChange), nil, &logs)
	if logs.Total != 2 {
		t.Errorf("role change audit entries = %d, want 2", logs.Total)
	} else if last := logs.Items[0]; last.TargetID != itoa(bob.ID) || last.Detail["from"] != "admin" || last.Detail["to"] != "user" {
		t.Errorf("role change entry = %+v", last)
	}
}

func TestLastAdmin(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin()
	var me store.User
	do(t, admin, "GET", e.api("/auth/me"), nil, &me)
	bob, bobClient := e.addUser(admin, "bob", store.UserRoleAdmin)

	// With admin disabled, bob is the last enabled administrator.
	disabled, enabled := true, false
	if code := do(t, bobClient, "PATCH", e.api("/users/"+itoa(me.ID)), updateUserRequest{Disabled: &disabled}, nil); code != http.StatusOK {
		t.Fatalf("disable admin = %d", code)
	}
	user := store.UserRoleUser
	if err := e.store.SetUserAccess(t.Context(), bob.ID, store.UserAccess{Role: &user}); !errors.Is(err, store.ErrLastAdmin) {
		t.Errorf("demote last admin = %v, want ErrLastAdmin", err)
	}
	if err := e.store.SetUserAccess(t.Context(), bob.ID, store.UserAccess{Disabled: &disabled}); !errors.Is(err, store.ErrLastAdmin) {
		t.Errorf("disable last admin = %v, want ErrLastAdmin", err)
	}
	if u, err := e.store.User(t.Context(), bob.ID); err != nil || u.Role != store.UserRoleAdmin || u.Disabled {
		t.Errorf("bob after rejected changes = %+v %v", u, err)
	}
	if code := do(t, bobClient, "PATCH", e.api("/users/"+itoa(me.ID)), updateUserRequest{Disabled: &enabled}, nil); code != http.StatusOK {
		t.Fatalf("enable admin = %d", code)
	}

	// Two administrators demoting each other at the same time: exactly one
	// succeeds, the other is refused as forbidden or as the last admin.
	admin = e.login("admin", "admin-password-1")
	for range 5 {
		codes := make([]int, 2)
		var wg sync.WaitGroup
		for i, c := range []struct {
			client *http.Client
			target int64
		}{{admin, bob.ID}, {bobClient, me.ID}} {
			wg.Go(func() {
				codes[i] = do(t, c.client, "PATCH", e.api("/users/"+itoa(c.target)), updateUserRequest{Role: &user}, nil)
			})
		}
		wg.Wait()
		slices.Sort(codes)
		if codes[0] != http.StatusOK || (codes[1] != http.StatusForbidden && codes[1] != http.StatusConflict) {
			t.Fatalf("concurrent demotions = %v", codes)
		}
		users, err := e.store.Users(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if n := len(slices.DeleteFunc(users, func(u store.User) bool { return !u.IsAdmin() || u.Disabled })); n != 1 {
			t.Fatalf("%d enabled administrators remain", n)
		}
		promote := store.UserRoleAdmin
		for _, id := range []int64{me.ID, bob.ID} {
			if err := e.store.SetUserAccess(t.Context(), id, store.UserAccess{Role: &promote}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestDirectoryUser(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin()
	ldap := &store.User{Username: "alice", Source: store.SourceLDAP, DisplayName: "Alice Liu", Email: "alice@example.com",
		LDAPDN: "CN=Alice Liu,OU=Staff,DC=example,DC=com"}
	if err := e.store.CreateUser(t.Context(), ldap); err != nil {
		t.Fatal(err)
	}
	var users []store.User
	do(t, admin, "GET", e.api("/users"), nil, &users)
	i := slices.IndexFunc(users, func(u store.User) bool { return u.ID == ldap.ID })
	if i < 0 || users[i].Role != store.UserRoleUser || users[i].Source != store.SourceLDAP || users[i].DisplayName != "Alice Liu" || users[i].Email != "alice@example.com" {
		t.Fatalf("users = %+v", users)
	}
	var errBody errorBody
	if code := do(t, admin, "POST", e.api("/users/"+itoa(ldap.ID)+"/password"), resetPasswordRequest{"temporary-password"}, &errBody); code != http.StatusForbidden || errBody.Error.Code != "DIRECTORY_USER" {
		t.Errorf("reset directory user password = %d %+v", code, errBody)
	}
	// Without a password hash the user cannot sign in with a password.
	if code := do(t, e.browser(), "POST", e.api("/auth/login"), loginRequest{"alice", ""}, nil); code != http.StatusUnauthorized {
		t.Errorf("directory user password login = %d", code)
	}
	role := store.UserRoleAdmin
	var got store.User
	if code := do(t, admin, "PATCH", e.api("/users/"+itoa(ldap.ID)), updateUserRequest{Role: &role}, &got); code != http.StatusOK || got.Role != store.UserRoleAdmin {
		t.Errorf("promote directory user = %d %+v", code, got)
	}
}

// TestMigrateExistingUsers checks that users created before roles existed
// become administrators and still sign in.
func TestMigrateExistingUsers(t *testing.T) {
	e := newTestEnv(t)
	m, err := migrate.New("file://../store/migrations", "pgx5"+strings.TrimPrefix(e.dsn, "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(2); err != nil {
		t.Fatal(err)
	}
	if srcErr, dbErr := m.Close(); srcErr != nil || dbErr != nil {
		t.Fatal(srcErr, dbErr)
	}
	hash, err := crypto.HashPassword("legacy-password")
	if err != nil {
		t.Fatal(err)
	}
	conn := e.storePool(t)
	if _, err := conn.Exec(t.Context(), "INSERT INTO users (username, password_hash) VALUES ('legacy', $1), ('legacy2', $1)", hash); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Migrate(); err != nil {
		t.Fatal(err)
	}

	c := e.login("legacy", "legacy-password")
	var me store.User
	if do(t, c, "GET", e.api("/auth/me"), nil, &me); me.Role != store.UserRoleAdmin || me.Source != store.SourceLocal {
		t.Errorf("migrated user = %+v", me)
	}
	if code := do(t, c, "GET", e.api("/users"), nil, nil); code != http.StatusOK {
		t.Errorf("migrated user lists users = %d", code)
	}
}
