package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseDefaults(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "0.0.0.0:8443" || cfg.AgentListen != "" || cfg.Auth.SessionTTL.Std() != 12*time.Hour ||
		cfg.Agent.HeartbeatTimeout.Std() != time.Minute || cfg.Location == nil {
		t.Errorf("defaults: %+v", cfg)
	}
}

func TestParseExample(t *testing.T) {
	cfg, err := Load("../../../deploy/server.yaml.example")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AgentListen != "0.0.0.0:9443" || cfg.Database.Host != "pg-host" || cfg.Database.SSLMode != "require" {
		t.Errorf("example: %+v", cfg)
	}
}

func TestTrustedProxies(t *testing.T) {
	cfg, err := Parse([]byte(`trusted_proxies: [127.0.0.1, "10.1.2.3/8", "::1"]`))
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(cfg.Proxies); got != "[127.0.0.1/32 10.0.0.0/8 ::1/128]" {
		t.Errorf("proxies = %s", got)
	}
	for _, bad := range []string{"nginx", "10.0.0.0/33", "fe80::1%eth0"} {
		if _, err := Parse([]byte(`trusted_proxies: ["` + bad + `"]`)); err == nil || !strings.Contains(err.Error(), "trusted_proxies") {
			t.Errorf("trusted_proxies %q: err = %v", bad, err)
		}
	}
}

func TestZone(t *testing.T) {
	for tz, want := range map[string]string{"Europe/Berlin": "Europe/Berlin", "UTC": "UTC"} {
		cfg, err := Parse([]byte("timezone: " + tz))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Zone != want {
			t.Errorf("timezone %s: zone = %q, want %q", tz, cfg.Zone, want)
		}
	}
	for env, want := range map[string]string{
		"Europe/Berlin":                     "Europe/Berlin",
		":Asia/Shanghai":                    "Asia/Shanghai",
		"/usr/share/zoneinfo/Europe/Berlin": "Europe/Berlin",
		"":                                  "UTC",
		"/nonexistent/zoneinfo/Not/A_Zone":  "",
	} {
		t.Setenv("TZ", env)
		if got := zoneName("Local"); got != want {
			t.Errorf("TZ=%q: zone = %q, want %q", env, got, want)
		}
	}
}

func TestPasswordFromEnv(t *testing.T) {
	t.Setenv(EnvDBPassword, "p@ss/word")
	cfg, err := Parse([]byte("database: {password: inline}"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Database.Password != "p@ss/word" {
		t.Errorf("password = %q", cfg.Database.Password)
	}
	dsn := cfg.Database.DSN()
	want := "postgres://backup:p%40ss%2Fword@localhost:5432/backup?application_name=backup-server&sslmode=require"
	if dsn != want {
		t.Errorf("dsn = %s\nwant  %s", dsn, want)
	}
}

func TestSameListenSharesPort(t *testing.T) {
	cfg, err := Parse([]byte(`{listen: "127.0.0.1:8443", agent_listen: "127.0.0.1:8443"}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AgentListen != "" {
		t.Errorf("agent_listen = %q, want shared", cfg.AgentListen)
	}
}

func TestValidate(t *testing.T) {
	tests := []struct{ doc, want string }{
		{"unknown: 1", "unknown"},
		{"listen: nonsense", "listen"},
		{"tls: {cert: server.crt}", "tls.cert"},
		{"database: {sslmode: prefer}", "sslmode"},
		{"database: {port: 0}", "database.port"},
		{"auth: {session_ttl: 10s}", "session_ttl"},
		{"agent: {heartbeat_timeout: 15s}", "heartbeat_timeout"},
		{"timezone: Mars/Base", "timezone"},
		{"log: {level: trace}", "log.level"},
		{"assistant: {enabled: true, base_url: ftp://x}", "assistant.base_url"},
		{"assistant: {enabled: true, models: []}", "assistant.models"},
		{"assistant: {enabled: true, api_key_file: key}", "assistant.api_key_file"},
		{"assistant: {enabled: true, reasoning_effort: extreme}", "reasoning_effort"},
		{"assistant: {enabled: true, timeout: 1s}", "assistant.timeout"},
		{"assistant: {enabled: true, max_tool_rounds: 0}", "max_tool_rounds"},
		{"ldap: {enabled: true, bind_dn: x, base_dn: y}", "ldap: host"},
		{"ldap: {enabled: true, host: dc, bind_dn: x, base_dn: y, encryption: ssl}", "ldap.encryption"},
		{"ldap: {enabled: true, host: dc, bind_dn: x, base_dn: y, port: 70000}", "ldap.port"},
		{"ldap: {enabled: true, host: dc, bind_dn: x, base_dn: y, ca_cert_file: ca.crt}", "ldap.ca_cert_file"},
		{"ldap: {enabled: true, host: dc, bind_dn: x, base_dn: y, bind_password_file: pw}", "ldap.bind_password_file"},
		{"ldap: {enabled: true, host: dc, bind_dn: x, base_dn: y, timeout: 0s}", "ldap.timeout"},
	}
	for _, tt := range tests {
		_, err := Parse([]byte(tt.doc))
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", tt.doc, err, tt.want)
		}
	}
}

func TestAssistantAPIKey(t *testing.T) {
	cfg, err := Parse([]byte("assistant: {enabled: false, models: []}"))
	if err != nil || len(cfg.Assistant.Models) != 0 || cfg.Assistant.ReadAPIKey() != nil {
		t.Fatalf("a disabled assistant needs no models or key: %+v, %v", cfg.Assistant, err)
	}

	key := filepath.Join(t.TempDir(), "openai.key")
	if err := os.WriteFile(key, []byte("sk-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Parse([]byte("assistant: {enabled: true, api_key_file: " + key + "}"))
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Assistant
	if a.Models[0] != "gpt-6.1-sol" || a.BaseURL != "https://api.openai.com/v1" || a.MaxToolRounds != 8 {
		t.Errorf("assistant defaults = %+v", a)
	}
	if err := a.ReadAPIKey(); err != nil || a.APIKey != "sk-file" || a.APIKeySource != KeySourceFile {
		t.Errorf("key from file = %q %q, %v", a.APIKey, a.APIKeySource, err)
	}
	t.Setenv(EnvOpenAIKey, "sk-env")
	if err := a.ReadAPIKey(); err != nil || a.APIKey != "sk-env" || a.APIKeySource != KeySourceEnv {
		t.Errorf("key from environment = %q %q, %v", a.APIKey, a.APIKeySource, err)
	}
	// Without a file or environment variable the key is set on the web.
	t.Setenv(EnvOpenAIKey, "")
	for _, file := range []string{"", filepath.Join(t.TempDir(), "missing.key")} {
		a.APIKeyFile = file
		if err := a.ReadAPIKey(); err != nil || a.APIKey != "" || a.APIKeySource != "" {
			t.Errorf("file %q: key = %q %q, %v", file, a.APIKey, a.APIKeySource, err)
		}
	}
	a.APIKeyFile = t.TempDir()
	if err := a.ReadAPIKey(); err == nil {
		t.Error("unreadable key file: no error")
	}
}

func TestLDAP(t *testing.T) {
	cfg, err := Parse([]byte("ldap: {enabled: false}"))
	if err != nil || cfg.LDAP.ReadBindPassword() != nil {
		t.Fatalf("disabled LDAP needs nothing: %v", err)
	}
	l := cfg.LDAP
	if l.Encryption != "start_tls" || !l.VerifyCertificates || l.UIDAttribute != "sAMAccountName" || l.Timeout.Std() != 10*time.Second || l.Port != 0 {
		t.Errorf("defaults = %+v", l)
	}

	file := filepath.Join(t.TempDir(), "ldap.password")
	if err := os.WriteFile(file, []byte(" pass word \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Parse([]byte("ldap: {enabled: true, host: dc, bind_dn: x, base_dn: y, bind_password_file: " + file + "}"))
	if err != nil {
		t.Fatal(err)
	}
	l = cfg.LDAP
	if err := l.ReadBindPassword(); err != nil || l.BindPassword != " pass word " {
		t.Errorf("password from file = %q, %v", l.BindPassword, err)
	}
	t.Setenv(EnvLDAPBindPassword, "from-env")
	if err := l.ReadBindPassword(); err != nil || l.BindPassword != "from-env" {
		t.Errorf("password from environment = %q, %v", l.BindPassword, err)
	}
	// A missing password stops the server.
	t.Setenv(EnvLDAPBindPassword, "")
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"", filepath.Join(t.TempDir(), "missing"), empty} {
		l.BindPasswordFile = f
		if err := l.ReadBindPassword(); err == nil {
			t.Errorf("password file %q: no error", f)
		}
	}
}
