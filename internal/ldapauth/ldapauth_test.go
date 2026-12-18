package ldapauth

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
)

func testConfig() Config {
	return Config{Host: "dc01.corp.example.com", BindDN: "CN=LDAP Bind,CN=Users,DC=corp,DC=example,DC=com",
		BindPassword: "secret", BaseDN: "DC=corp,DC=example,DC=com"}
}

func TestIdentityFilter(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"jdoe", "(sAMAccountName=jdoe)"},
		{`CORP\jdoe`, "(sAMAccountName=jdoe)"},
		{`corp.example.com\jdoe`, "(sAMAccountName=jdoe)"},
		{"jdoe@corp.example.com", "(|(userPrincipalName=jdoe@corp.example.com)(mail=jdoe@corp.example.com))"},
		{`CORP\jdoe@corp.example.com`, "(|(userPrincipalName=jdoe@corp.example.com)(mail=jdoe@corp.example.com))"},
		// Filter metacharacters are escaped, so they cannot widen the search.
		{"*", `(sAMAccountName=\2a)`},
		{"j*)(objectClass=*", `(sAMAccountName=j\2a\29\28objectClass=\2a)`},
		{"a\x00b", `(sAMAccountName=a\00b)`},
		{"*)(mail=*@x", `(|(userPrincipalName=\2a\29\28mail=\2a@x)(mail=\2a\29\28mail=\2a@x))`},
	} {
		got := identityFilter("sAMAccountName", tc.in)
		if got != tc.want {
			t.Errorf("identityFilter(%q) = %s, want %s", tc.in, got, tc.want)
		}
		if _, err := ldap.CompileFilter(got); err != nil {
			t.Errorf("identityFilter(%q) = %s: %v", tc.in, got, err)
		}
	}
	if got := identityFilter("uid", "jdoe"); got != "(uid=jdoe)" {
		t.Errorf("uid attribute: %s", got)
	}
}

func TestUserFilter(t *testing.T) {
	cfg := testConfig()
	cfg.ExtraFilter = "(department=IT)"
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f := c.userFilter("jdoe")
	want := "(&(objectCategory=person)(objectClass=user)(!(userAccountControl:1.2.840.113556.1.4.803:=2))(sAMAccountName=jdoe)(department=IT))"
	if f != want {
		t.Errorf("userFilter = %s\nwant %s", f, want)
	}
	if _, err := ldap.CompileFilter(f); err != nil {
		t.Error(err)
	}
}

func TestDefaults(t *testing.T) {
	c := Config{}.withDefaults()
	if c.Encryption != EncryptionStartTLS || c.Port != 389 || c.UIDAttribute != "sAMAccountName" || c.Timeout != 10*time.Second {
		t.Errorf("defaults = %+v", c)
	}
	if c := (Config{Encryption: EncryptionLDAPS}).withDefaults(); c.Port != 636 {
		t.Errorf("simple_tls port = %d", c.Port)
	}
	if c := (Config{Encryption: EncryptionPlain}).withDefaults(); c.Port != 389 {
		t.Errorf("plain port = %d", c.Port)
	}
	if c := (Config{Port: 3268}).withDefaults(); c.Port != 3268 {
		t.Errorf("explicit port = %d", c.Port)
	}
}

func TestValidate(t *testing.T) {
	if err := testConfig().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Config){
		"host":          func(c *Config) { c.Host = "" },
		"bind_dn":       func(c *Config) { c.BindDN = "" },
		"bind password": func(c *Config) { c.BindPassword = "" },
		"base_dn":       func(c *Config) { c.BaseDN = "not a dn" },
		"empty base_dn": func(c *Config) { c.BaseDN = "" },
		"encryption":    func(c *Config) { c.Encryption = "ssl" },
		"port":          func(c *Config) { c.Port = 70000 },
		"uid_attribute": func(c *Config) { c.UIDAttribute = "uid)(x=*" },
		"extra_filter":  func(c *Config) { c.ExtraFilter = "(department=IT" },
	} {
		c := testConfig()
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
		if _, err := New(c); err == nil {
			t.Errorf("New with bad %s: no error", name)
		}
	}
}

func TestUserBindError(t *testing.T) {
	if err := userBindError(nil); err != nil {
		t.Errorf("nil = %v", err)
	}
	if err := userBindError(ldap.NewError(ldap.LDAPResultInvalidCredentials, errors.New("data 52e"))); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("code 49 = %v", err)
	}
	for _, code := range []uint16{ldap.LDAPResultBusy, ldap.LDAPResultUnavailable, ldap.LDAPResultOperationsError, ldap.ErrorNetwork} {
		if err := userBindError(ldap.NewError(code, errors.New("x"))); err == nil || errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("code %d = %v, want an infrastructure error", code, err)
		}
	}
}

// An empty password would be an anonymous bind that AD accepts, so it is
// refused before connecting; the unroutable host would fail otherwise.
func TestEmptyCredentials(t *testing.T) {
	cfg := testConfig()
	cfg.Host, cfg.Timeout = "192.0.2.1", 100*time.Millisecond
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range [][2]string{{"jdoe", ""}, {"", "password"}, {"  ", "password"}} {
		if _, err := c.Authenticate(tc[0], tc[1]); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("Authenticate(%q, %q) = %v", tc[0], tc[1], err)
		}
	}
	if _, err := c.Authenticate("jdoe", "password"); err == nil || errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("unreachable DC = %v, want a connection error", err)
	}
}

// TestDirectory runs against a real domain controller described by
// BACKUP_TEST_LDAP_* environment variables; it is skipped by default.
func TestDirectory(t *testing.T) {
	env := func(name string) string { return os.Getenv("BACKUP_TEST_LDAP_" + name) }
	if env("HOST") == "" {
		t.Skip("BACKUP_TEST_LDAP_HOST not set")
	}
	port, _ := strconv.Atoi(env("PORT"))
	c, err := New(Config{
		Host: env("HOST"), Port: port, Encryption: Encryption(env("ENCRYPTION")), VerifyCertificates: env("INSECURE") == "",
		BindDN: env("BIND_DN"), BindPassword: env("BIND_PASSWORD"), BaseDN: env("BASE_DN"),
	})
	if err != nil {
		t.Fatal(err)
	}
	user, password := env("USER"), env("PASSWORD")
	u, err := c.Authenticate(user, password)
	if err != nil {
		t.Fatalf("Authenticate(%s) = %v", user, err)
	}
	t.Logf("authenticated %+v", u)
	if u.DN == "" || !strings.EqualFold(u.SAMAccountName, user[strings.LastIndex(user, `\`)+1:]) && !strings.Contains(user, "@") {
		t.Errorf("user = %+v", u)
	}
	if _, err := c.Authenticate(user, password+"-wrong"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("wrong password = %v", err)
	}
	if _, err := c.Authenticate("no-such-user-"+strconv.FormatInt(time.Now().UnixNano(), 36), password); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("unknown user = %v", err)
	}
}
