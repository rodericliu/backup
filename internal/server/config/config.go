// Package config loads the backup-server configuration file (PRD 10.1).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/rodericliu/backup/internal/api"
)

// DefaultPath is the default location of the server configuration file.
const DefaultPath = "/etc/backup-server/server.yaml"

// EnvDBPassword overrides database.password.
const EnvDBPassword = "BACKUP_DB_PASSWORD"

// Config is the server configuration.
type Config struct {
	// Listen serves the web UI and management API.
	Listen string `yaml:"listen"`
	// AgentListen serves the agent API; empty shares Listen.
	AgentListen string          `yaml:"agent_listen"`
	TLS         TLSConfig       `yaml:"tls"`
	Database    DatabaseConfig  `yaml:"database"`
	Secrets     SecretsConfig   `yaml:"secrets"`
	Auth        AuthConfig      `yaml:"auth"`
	Agent       AgentConfig     `yaml:"agent"`
	Log         LogConfig       `yaml:"log"`
	Assistant   AssistantConfig `yaml:"assistant"`
	LDAP        LDAPConfig      `yaml:"ldap"`
	MCP         MCPConfig       `yaml:"mcp"`

	// TrustedProxies are the addresses or CIDRs of reverse proxies in front
	// of Listen; the client IP of their requests is read from
	// X-Forwarded-For. Empty trusts no proxy.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// Timezone is used to align predicted schedules; it must match the
	// agents' timezone. An IANA name or "Local".
	Timezone string `yaml:"timezone"`

	// Proxies are the parsed TrustedProxies.
	Proxies []netip.Prefix `yaml:"-"`
	// Location is the parsed Timezone.
	Location *time.Location `yaml:"-"`
	// Zone is the IANA name of Location, with "Local" resolved; empty when
	// the local time zone has no known name. The web UI shows times in it.
	Zone string `yaml:"-"`
}

// TLSConfig is the server certificate issued by `backup-server cert issue`.
type TLSConfig struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

// DatabaseConfig locates the PostgreSQL database.
type DatabaseConfig struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Name     string `yaml:"name"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	// SSLMode is disable, require or verify-full.
	SSLMode  string `yaml:"sslmode"`
	MaxConns int32  `yaml:"max_conns"`
}

// SecretsConfig locates the key that encrypts MySQL credentials.
type SecretsConfig struct {
	MasterKeyFile string `yaml:"master_key_file"`
}

// AuthConfig configures browser sessions.
type AuthConfig struct {
	SessionTTL api.Duration `yaml:"session_ttl"`
	// BootstrapAdmin is created with a random password when no user exists.
	BootstrapAdmin string `yaml:"bootstrap_admin"`
}

// AgentConfig configures agent supervision.
type AgentConfig struct {
	// HeartbeatTimeout marks a host offline (PRD H-4).
	HeartbeatTimeout api.Duration `yaml:"heartbeat_timeout"`
}

// LogConfig configures server logging.
type LogConfig struct {
	Level string `yaml:"level"`
	// Dir receives daily rotated JSON logs; empty logs to stderr.
	Dir string `yaml:"dir"`
}

// AssistantConfig configures the read-only AI assistant, which answers
// questions about backups with an OpenAI model through the Responses API.
type AssistantConfig struct {
	Enabled bool `yaml:"enabled"`
	// BaseURL is the API root, for a proxy or gateway.
	BaseURL string `yaml:"base_url"`
	// APIKeyFile holds the API key when none is set on the web; EnvOpenAIKey
	// overrides it. Optional.
	APIKeyFile string `yaml:"api_key_file"`
	// Models are offered in the chat window; the first is the default.
	Models []string `yaml:"models"`
	// ReasoningEffort is passed to reasoning models; empty leaves the
	// model default.
	ReasoningEffort string `yaml:"reasoning_effort"`
	// Timeout bounds one model request.
	Timeout api.Duration `yaml:"timeout"`
	// MaxToolRounds bounds the model requests of one answer.
	MaxToolRounds int `yaml:"max_tool_rounds"`

	// APIKey is read from EnvOpenAIKey or APIKeyFile by ReadAPIKey.
	APIKey string `yaml:"-"`
	// APIKeySource is where APIKey was read from: KeySourceEnv,
	// KeySourceFile, or empty when neither holds a key.
	APIKeySource string `yaml:"-"`
}

// MCPConfig configures the read-only MCP endpoint /mcp, which MCP clients
// use with personal API tokens.
type MCPConfig struct {
	Enabled bool `yaml:"enabled"`
}

// LDAPConfig configures signing in with Windows AD accounts.
type LDAPConfig struct {
	Enabled bool   `yaml:"enabled"`
	Host    string `yaml:"host"`
	// Port 0 uses 389 for start_tls and plain, 636 for simple_tls.
	Port int `yaml:"port"`
	// Encryption is start_tls, simple_tls or plain.
	Encryption         string `yaml:"encryption"`
	VerifyCertificates bool   `yaml:"verify_certificates"`
	// CACertFile verifies the domain controller with an internal CA;
	// optional.
	CACertFile string `yaml:"ca_cert_file"`
	BindDN     string `yaml:"bind_dn"`
	// BindPasswordFile holds the service account password; EnvLDAPBindPassword
	// overrides it.
	BindPasswordFile string       `yaml:"bind_password_file"`
	BaseDN           string       `yaml:"base_dn"`
	UIDAttribute     string       `yaml:"uid_attribute"`
	ExtraFilter      string       `yaml:"extra_filter"`
	Timeout          api.Duration `yaml:"timeout"`

	// BindPassword is read by ReadBindPassword.
	BindPassword string `yaml:"-"`
}

// EnvLDAPBindPassword overrides ldap.bind_password_file.
const EnvLDAPBindPassword = "BACKUP_LDAP_BIND_PASSWORD"

// ReadBindPassword loads the service account password of an enabled
// directory from EnvLDAPBindPassword or BindPasswordFile; it must not be
// empty.
func (l *LDAPConfig) ReadBindPassword() error {
	l.BindPassword = ""
	if !l.Enabled {
		return nil
	}
	if pw := os.Getenv(EnvLDAPBindPassword); pw != "" {
		l.BindPassword = pw
		return nil
	}
	if l.BindPasswordFile == "" {
		return fmt.Errorf("ldap: set bind_password_file or %s", EnvLDAPBindPassword)
	}
	b, err := os.ReadFile(l.BindPasswordFile)
	if err != nil {
		return fmt.Errorf("ldap: read bind password: %w", err)
	}
	// Keep inner spaces; drop the trailing newline of the file.
	l.BindPassword = strings.TrimRight(string(b), "\r\n")
	if l.BindPassword == "" {
		return fmt.Errorf("ldap: %s is empty", l.BindPasswordFile)
	}
	return nil
}

// EnvOpenAIKey overrides assistant.api_key_file.
const EnvOpenAIKey = "BACKUP_OPENAI_API_KEY"

// Sources of the assistant API key.
const (
	KeySourceEnv  = "env"
	KeySourceFile = "file"
)

// ReadAPIKey loads the API key of an enabled assistant from EnvOpenAIKey or
// APIKeyFile. A missing or empty file is not an error: the key can be set on
// the web instead.
func (a *AssistantConfig) ReadAPIKey() error {
	a.APIKey, a.APIKeySource = "", ""
	if !a.Enabled {
		return nil
	}
	if k := strings.TrimSpace(os.Getenv(EnvOpenAIKey)); k != "" {
		a.APIKey, a.APIKeySource = k, KeySourceEnv
		return nil
	}
	if a.APIKeyFile == "" {
		return nil
	}
	b, err := os.ReadFile(a.APIKeyFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("assistant: read API key: %w", err)
	}
	if k := string(bytes.TrimSpace(b)); k != "" {
		a.APIKey, a.APIKeySource = k, KeySourceFile
	}
	return nil
}

// Default returns the configuration used for omitted fields.
func Default() Config {
	return Config{
		Listen: "0.0.0.0:8443",
		TLS: TLSConfig{
			Cert: "/etc/backup-server/tls/server.crt",
			Key:  "/etc/backup-server/tls/server.key",
		},
		Database: DatabaseConfig{Host: "localhost", Port: 5432, Name: "backup", User: "backup", SSLMode: "require", MaxConns: 10},
		Secrets:  SecretsConfig{MasterKeyFile: "/etc/backup-server/master.key"},
		Auth:     AuthConfig{SessionTTL: api.Duration(12 * time.Hour), BootstrapAdmin: "admin"},
		Agent:    AgentConfig{HeartbeatTimeout: api.Duration(60 * time.Second)},
		Log:      LogConfig{Level: "info", Dir: "/var/log/backup-server"},
		Assistant: AssistantConfig{
			BaseURL:       "https://api.openai.com/v1",
			Models:        []string{"gpt-6.1-sol"},
			Timeout:       api.Duration(3 * time.Minute),
			MaxToolRounds: 8,
		},
		LDAP: LDAPConfig{
			Encryption:         "start_tls",
			VerifyCertificates: true,
			UIDAttribute:       "sAMAccountName",
			Timeout:            api.Duration(10 * time.Second),
		},
		Timezone: "Local",
	}
}

// Load reads and validates the configuration file at path.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes and validates a YAML document. The database password may be
// overridden by the BACKUP_DB_PASSWORD environment variable.
func Parse(b []byte) (*Config, error) {
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if pw, ok := os.LookupEnv(EnvDBPassword); ok {
		cfg.Database.Password = pw
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) validate() error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}
	for name, addr := range map[string]string{"listen": c.Listen, "agent_listen": c.AgentListen} {
		if addr == "" && name == "agent_listen" {
			continue
		}
		if _, _, err := net.SplitHostPort(addr); err != nil {
			add("%s %q: %v", name, addr, err)
		}
	}
	if c.AgentListen == c.Listen {
		c.AgentListen = ""
	}
	c.Proxies = nil
	for _, p := range c.TrustedProxies {
		prefix, err := parsePrefix(p)
		if err != nil {
			add("trusted_proxies %q: must be an IP address or CIDR", p)
			continue
		}
		c.Proxies = append(c.Proxies, prefix)
	}
	for name, path := range map[string]string{
		"tls.cert":                c.TLS.Cert,
		"tls.key":                 c.TLS.Key,
		"secrets.master_key_file": c.Secrets.MasterKeyFile,
	} {
		if !filepath.IsAbs(path) {
			add("%s %q: must be an absolute path", name, path)
		}
	}
	if c.Log.Dir != "" && !filepath.IsAbs(c.Log.Dir) {
		add("log.dir %q: must be an absolute path", c.Log.Dir)
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		add("log.level %q: must be debug, info, warn or error", c.Log.Level)
	}
	d := &c.Database
	if d.Host == "" || d.Name == "" || d.User == "" {
		add("database: host, name and user are required")
	}
	if d.Port < 1 || d.Port > 65535 {
		add("database.port %d: out of range", d.Port)
	}
	switch d.SSLMode {
	case "disable", "require", "verify-full":
	default:
		add("database.sslmode %q: must be disable, require or verify-full", d.SSLMode)
	}
	if d.MaxConns < 1 {
		add("database.max_conns %d: must be at least 1", d.MaxConns)
	}
	if c.Auth.SessionTTL.Std() < time.Minute {
		add("auth.session_ttl %s: must be at least 1m", c.Auth.SessionTTL)
	}
	if c.Auth.BootstrapAdmin == "" {
		add("auth.bootstrap_admin: required")
	}
	if c.Agent.HeartbeatTimeout.Std() < 30*time.Second {
		add("agent.heartbeat_timeout %s: must be at least 30s (agents send a heartbeat every 15s)", c.Agent.HeartbeatTimeout)
	}
	if a := &c.Assistant; a.Enabled {
		if u, err := url.Parse(a.BaseURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			add("assistant.base_url %q: must be an http(s) URL", a.BaseURL)
		}
		if a.APIKeyFile != "" && !filepath.IsAbs(a.APIKeyFile) {
			add("assistant.api_key_file %q: must be an absolute path", a.APIKeyFile)
		}
		if len(a.Models) == 0 || slices.Contains(a.Models, "") {
			add("assistant.models: at least one model name is required")
		}
		switch a.ReasoningEffort {
		case "", "none", "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			add("assistant.reasoning_effort %q: unknown effort", a.ReasoningEffort)
		}
		if a.Timeout.Std() < 10*time.Second {
			add("assistant.timeout %s: must be at least 10s", a.Timeout)
		}
		if a.MaxToolRounds < 1 || a.MaxToolRounds > 20 {
			add("assistant.max_tool_rounds %d: must be in [1, 20]", a.MaxToolRounds)
		}
	}
	if l := &c.LDAP; l.Enabled {
		if l.Host == "" || l.BindDN == "" || l.BaseDN == "" {
			add("ldap: host, bind_dn and base_dn are required")
		}
		if l.Port < 0 || l.Port > 65535 {
			add("ldap.port %d: out of range", l.Port)
		}
		switch l.Encryption {
		case "start_tls", "simple_tls", "plain":
		default:
			add("ldap.encryption %q: must be start_tls, simple_tls or plain", l.Encryption)
		}
		for name, path := range map[string]string{"ldap.ca_cert_file": l.CACertFile, "ldap.bind_password_file": l.BindPasswordFile} {
			if path != "" && !filepath.IsAbs(path) {
				add("%s %q: must be an absolute path", name, path)
			}
		}
		if l.Timeout.Std() < time.Second || l.Timeout.Std() > time.Minute {
			add("ldap.timeout %s: must be in [1s, 1m]", l.Timeout)
		}
	}
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		add("timezone %q: %v", c.Timezone, err)
	}
	c.Location = loc
	if err == nil {
		c.Zone = zoneName(c.Timezone)
	}
	return errors.Join(errs...)
}

// parsePrefix parses a CIDR, or an IP address as a single-address prefix.
func parsePrefix(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		return p.Masked(), err
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	if a.Zone() != "" {
		return netip.Prefix{}, errors.New("zoned address")
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// zoneName returns the IANA name of a time zone accepted by
// time.LoadLocation, resolving "Local" from $TZ or /etc/localtime the way the
// Go runtime does. It returns "" when the local zone has no known name.
func zoneName(tz string) string {
	switch tz {
	case "", "UTC":
		return "UTC"
	case "Local":
	default:
		return tz
	}
	if v, ok := os.LookupEnv("TZ"); ok {
		v = strings.TrimPrefix(v, ":")
		if v == "" || v == "UTC" {
			return "UTC"
		}
		if !filepath.IsAbs(v) {
			return v
		}
		return zoneinfoName(v)
	}
	p, err := os.Readlink("/etc/localtime")
	if errors.Is(err, fs.ErrNotExist) {
		return "UTC"
	}
	if err == nil {
		if name := zoneinfoName(p); name != "" {
			return name
		}
	}
	if b, err := os.ReadFile("/etc/timezone"); err == nil {
		if name := strings.TrimSpace(string(b)); name != "" {
			if _, err := time.LoadLocation(name); err == nil {
				return name
			}
		}
	}
	return ""
}

// zoneinfoName extracts "Europe/Berlin" from a path such as
// /usr/share/zoneinfo/Europe/Berlin.
func zoneinfoName(path string) string {
	const dir = "zoneinfo/"
	i := strings.LastIndex(path, dir)
	if i < 0 {
		return ""
	}
	name := path[i+len(dir):]
	if _, err := time.LoadLocation(name); err != nil {
		return ""
	}
	return name
}

// DSN returns the PostgreSQL connection URL.
func (d *DatabaseConfig) DSN() string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(d.User, d.Password),
		Host:   net.JoinHostPort(d.Host, strconv.Itoa(d.Port)),
		Path:   "/" + d.Name,
	}
	if d.Password == "" {
		u.User = url.User(d.User)
	}
	q := url.Values{}
	q.Set("sslmode", d.SSLMode)
	q.Set("application_name", "backup-server")
	u.RawQuery = q.Encode()
	return u.String()
}
