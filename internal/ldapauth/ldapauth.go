// Package ldapauth authenticates users against Microsoft Active Directory
// over LDAP: bind as a service account, find the user, then bind as the user
// to verify the password.
package ldapauth

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
)

// ErrInvalidCredentials covers a wrong password, an unknown, ambiguous or
// disabled account and an empty password. Report all of them the same way.
var ErrInvalidCredentials = errors.New("ldapauth: invalid credentials")

// Encryption is how the connection to the domain controller is protected.
type Encryption string

const (
	// EncryptionStartTLS upgrades ldap:// on port 389 with StartTLS.
	EncryptionStartTLS Encryption = "start_tls"
	// EncryptionLDAPS uses ldaps:// on port 636.
	EncryptionLDAPS Encryption = "simple_tls"
	// EncryptionPlain sends passwords in cleartext.
	EncryptionPlain Encryption = "plain"
)

// LDAP_MATCHING_RULE_BIT_AND and the ACCOUNTDISABLE bit of userAccountControl.
const (
	oidBitAnd         = "1.2.840.113556.1.4.803"
	uacAccountDisable = 2
)

// Config describes the directory.
type Config struct {
	// Host is the domain controller; with TLS it must match its certificate.
	Host string
	// Port defaults to 389, or 636 for simple_tls.
	Port int
	// Encryption defaults to start_tls.
	Encryption         Encryption
	VerifyCertificates bool
	// RootCAs verifies the certificate; nil uses the system pool.
	RootCAs *x509.CertPool
	// BindDN and BindPassword are the service account that searches users.
	BindDN       string
	BindPassword string
	// BaseDN is the search base.
	BaseDN string
	// UIDAttribute matches login names without "@"; default sAMAccountName.
	UIDAttribute string
	// ExtraFilter is ANDed into the user search, for example "(department=IT)".
	ExtraFilter string
	// Timeout bounds connecting and every operation; default 10s.
	Timeout time.Duration
}

func (c Config) withDefaults() Config {
	if c.Encryption == "" {
		c.Encryption = EncryptionStartTLS
	}
	if c.Port == 0 {
		c.Port = 389
		if c.Encryption == EncryptionLDAPS {
			c.Port = 636
		}
	}
	if c.UIDAttribute == "" {
		c.UIDAttribute = "sAMAccountName"
	}
	if c.Timeout <= 0 {
		c.Timeout = 10 * time.Second
	}
	return c
}

// Validate reports configuration mistakes.
func (c Config) Validate() error {
	c = c.withDefaults()
	var errs []error
	if c.Host == "" {
		errs = append(errs, errors.New("host is required"))
	}
	if c.Port < 1 || c.Port > 65535 {
		errs = append(errs, fmt.Errorf("port %d: out of range", c.Port))
	}
	switch c.Encryption {
	case EncryptionStartTLS, EncryptionLDAPS, EncryptionPlain:
	default:
		errs = append(errs, fmt.Errorf("encryption %q: must be start_tls, simple_tls or plain", c.Encryption))
	}
	if c.BindDN == "" {
		errs = append(errs, errors.New("bind_dn is required"))
	}
	if c.BindPassword == "" {
		errs = append(errs, errors.New("the bind password is required"))
	}
	if _, err := ldap.ParseDN(c.BaseDN); err != nil || c.BaseDN == "" {
		errs = append(errs, fmt.Errorf("base_dn %q: not a DN", c.BaseDN))
	}
	if strings.ContainsAny(c.UIDAttribute, "()=*\\ ") {
		errs = append(errs, fmt.Errorf("uid_attribute %q: not an attribute name", c.UIDAttribute))
	}
	if c.ExtraFilter != "" {
		if _, err := ldap.CompileFilter(c.ExtraFilter); err != nil {
			errs = append(errs, fmt.Errorf("extra_filter %q: %v", c.ExtraFilter, err))
		}
	}
	return errors.Join(errs...)
}

// User is an authenticated directory user.
type User struct {
	DN string
	// SAMAccountName is the pre-Windows 2000 logon name.
	SAMAccountName    string
	UserPrincipalName string
	// DisplayName falls back to cn.
	DisplayName string
	Email       string
}

// Client authenticates against one directory. It is safe for concurrent
// use; every authentication uses its own connection.
type Client struct {
	cfg Config
}

// New validates cfg and returns a client.
func New(cfg Config) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("ldap: %w", err)
	}
	return &Client{cfg: cfg.withDefaults()}, nil
}

// Addr returns the host:port of the domain controller.
func (c *Client) Addr() string { return net.JoinHostPort(c.cfg.Host, strconv.Itoa(c.cfg.Port)) }

// Authenticate verifies a login name and password. Login names are jdoe,
// DOMAIN\jdoe, or a userPrincipalName or mail address. It returns
// ErrInvalidCredentials for bad credentials; other errors mean the directory
// is unavailable or misconfigured.
func (c *Client) Authenticate(username, password string) (*User, error) {
	username = strings.TrimSpace(username)
	// AD treats a bind with an empty password as an anonymous bind and
	// reports success.
	if username == "" || password == "" {
		return nil, ErrInvalidCredentials
	}
	conn, err := c.dial()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.Bind(c.cfg.BindDN, c.cfg.BindPassword); err != nil {
		return nil, fmt.Errorf("ldap: service account bind: %w", err)
	}
	entry, err := c.findUser(conn, username)
	if err != nil {
		return nil, err
	}
	if err := userBindError(conn.Bind(entry.DN, password)); err != nil {
		return nil, err
	}
	u := &User{
		DN:                entry.DN,
		SAMAccountName:    entry.GetAttributeValue("sAMAccountName"),
		UserPrincipalName: entry.GetAttributeValue("userPrincipalName"),
		DisplayName:       entry.GetAttributeValue("displayName"),
		Email:             entry.GetAttributeValue("mail"),
	}
	if u.DisplayName == "" {
		u.DisplayName = entry.GetAttributeValue("cn")
	}
	if u.SAMAccountName == "" {
		return nil, fmt.Errorf("ldap: %s has no sAMAccountName", entry.DN)
	}
	return u, nil
}

// userBindError maps the result of the user bind: only invalidCredentials
// (49) means a wrong password.
func userBindError(err error) error {
	switch {
	case err == nil:
		return nil
	case ldap.IsErrorWithCode(err, ldap.LDAPResultInvalidCredentials):
		return ErrInvalidCredentials
	default:
		return fmt.Errorf("ldap: user bind: %w", err)
	}
}

func (c *Client) dial() (*ldap.Conn, error) {
	addr := c.Addr()
	tlsCfg := &tls.Config{
		ServerName:         c.cfg.Host,
		RootCAs:            c.cfg.RootCAs,
		InsecureSkipVerify: !c.cfg.VerifyCertificates,
		MinVersion:         tls.VersionTLS12,
	}
	dialer := ldap.DialWithDialer(&net.Dialer{Timeout: c.cfg.Timeout})
	var (
		conn *ldap.Conn
		err  error
	)
	switch c.cfg.Encryption {
	case EncryptionLDAPS:
		conn, err = ldap.DialURL("ldaps://"+addr, dialer, ldap.DialWithTLSConfig(tlsCfg))
	case EncryptionStartTLS:
		conn, err = ldap.DialURL("ldap://"+addr, dialer)
		if err == nil {
			conn.SetTimeout(c.cfg.Timeout)
			if err = conn.StartTLS(tlsCfg); err != nil {
				conn.Close()
			}
		}
	default:
		conn, err = ldap.DialURL("ldap://"+addr, dialer)
	}
	if err != nil {
		return nil, fmt.Errorf("ldap: connect to %s: %w", addr, err)
	}
	conn.SetTimeout(c.cfg.Timeout)
	return conn, nil
}

// userFilter matches enabled user accounts with the login name.
func (c *Client) userFilter(username string) string {
	return fmt.Sprintf("(&(objectCategory=person)(objectClass=user)(!(userAccountControl:%s:=%d))%s%s)",
		oidBitAnd, uacAccountDisable, identityFilter(c.cfg.UIDAttribute, username), c.cfg.ExtraFilter)
}

// identityFilter matches a login name: DOMAIN\jdoe drops the domain, names
// with "@" match userPrincipalName or mail, others uidAttribute.
func identityFilter(uidAttribute, username string) string {
	if i := strings.LastIndex(username, `\`); i >= 0 {
		username = username[i+1:]
	}
	e := ldap.EscapeFilter(username)
	if strings.Contains(username, "@") {
		return fmt.Sprintf("(|(userPrincipalName=%s)(mail=%s))", e, e)
	}
	return fmt.Sprintf("(%s=%s)", uidAttribute, e)
}

// findUser returns the only account matching username; none or several
// are invalid credentials.
func (c *Client) findUser(conn *ldap.Conn, username string) (*ldap.Entry, error) {
	req := ldap.NewSearchRequest(c.cfg.BaseDN, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases,
		2, int(c.cfg.Timeout/time.Second), false, c.userFilter(username),
		[]string{"sAMAccountName", "userPrincipalName", "cn", "displayName", "mail"}, nil)
	sr, err := conn.Search(req)
	if ldap.IsErrorWithCode(err, ldap.LDAPResultSizeLimitExceeded) {
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, fmt.Errorf("ldap: search user: %w", err)
	}
	if len(sr.Entries) != 1 {
		return nil, ErrInvalidCredentials
	}
	return sr.Entries[0], nil
}
