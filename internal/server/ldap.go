package server

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/rodericliu/backup/internal/ldapauth"
	"github.com/rodericliu/backup/internal/server/config"
	"github.com/rodericliu/backup/internal/store"
)

// Directory authenticates Windows AD users; *ldapauth.Client implements it.
type Directory interface {
	Authenticate(username, password string) (*ldapauth.User, error)
}

// NewDirectory returns the AD client configured in c, or nil when LDAP is
// disabled, and warnings about insecure settings. It reads the service
// account password and the CA certificate.
func NewDirectory(c *config.LDAPConfig) (*ldapauth.Client, []string, error) {
	if !c.Enabled {
		return nil, nil, nil
	}
	if err := c.ReadBindPassword(); err != nil {
		return nil, nil, err
	}
	cfg := ldapauth.Config{
		Host: c.Host, Port: c.Port, Encryption: ldapauth.Encryption(c.Encryption), VerifyCertificates: c.VerifyCertificates,
		BindDN: c.BindDN, BindPassword: c.BindPassword, BaseDN: c.BaseDN,
		UIDAttribute: c.UIDAttribute, ExtraFilter: c.ExtraFilter, Timeout: c.Timeout.Std(),
	}
	if c.CACertFile != "" {
		pem, err := os.ReadFile(c.CACertFile)
		if err != nil {
			return nil, nil, fmt.Errorf("ldap: read CA certificate: %w", err)
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, nil, fmt.Errorf("ldap: %s: no PEM certificate", c.CACertFile)
		}
	}
	client, err := ldapauth.New(cfg)
	if err != nil {
		return nil, nil, err
	}
	var warnings []string
	if cfg.Encryption == ldapauth.EncryptionPlain {
		warnings = append(warnings, "ldap.encryption is plain: AD passwords are sent to "+client.Addr()+" in cleartext; switch to start_tls")
	} else {
		if net.ParseIP(c.Host) != nil && c.VerifyCertificates {
			warnings = append(warnings, fmt.Sprintf("ldap.host %s is an IP address: certificate verification fails unless the certificate names this IP; use the host name", c.Host))
		}
		if !c.VerifyCertificates {
			warnings = append(warnings, "ldap.verify_certificates is false: the domain controller is not authenticated")
		}
	}
	return client, warnings, nil
}

// errDirectoryUnavailable is returned when AD cannot be asked.
var errDirectoryUnavailable = newError(http.StatusServiceUnavailable, "DIRECTORY_UNAVAILABLE",
	"Windows AD is unavailable; try again later")

// AuthConfig is the response of GET /auth/config, shown on the login page.
type AuthConfig struct {
	LDAP bool `json:"ldap"`
}

func (s *Server) authConfig(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, http.StatusOK, AuthConfig{LDAP: s.dir != nil})
}

// directoryLogin authenticates a user against AD and returns the matching
// platform user, created as a user on first login and updated from AD on
// later ones. It returns errInvalidCredentials for bad credentials and for
// accounts the platform refuses.
func (s *Server) directoryLogin(r *http.Request, username, password string) (*store.User, error) {
	ctx, ip := r.Context(), clientIP(r)
	du, err := s.dir.Authenticate(username, password)
	if errors.Is(err, ldapauth.ErrInvalidCredentials) {
		return nil, errInvalidCredentials
	}
	if err != nil {
		s.log.Error("AD login", "user", username, "ip", ip, "err", err)
		return nil, errDirectoryUnavailable
	}
	name := strings.ToLower(du.SAMAccountName)
	u, err := s.store.UserByName(ctx, name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return s.createDirectoryUser(r, name, du)
	case err != nil:
		return nil, err
	case u.Source != store.SourceLDAP:
		// A domain account must not take over a local account, such as the
		// bootstrap administrator.
		s.log.Warn("AD login refused: a local user has the same name", "user", name, "ip", ip)
		return nil, errInvalidCredentials
	case u.Disabled:
		s.log.Warn("AD login refused: user disabled on the platform", "user", name, "ip", ip)
		return nil, errInvalidCredentials
	}
	if u.DisplayName != du.DisplayName || u.Email != du.Email || u.LDAPDN != du.DN {
		if err := s.store.SetDirectoryAttributes(ctx, u.ID, du.DisplayName, du.Email, du.DN); err != nil {
			return nil, err
		}
		u.DisplayName, u.Email, u.LDAPDN = du.DisplayName, du.Email, du.DN
	}
	return u, nil
}

func (s *Server) createDirectoryUser(r *http.Request, name string, du *ldapauth.User) (*store.User, error) {
	u := &store.User{
		Username: name, Role: store.UserRoleUser, Source: store.SourceLDAP,
		DisplayName: du.DisplayName, Email: du.Email, LDAPDN: du.DN,
	}
	err := s.store.CreateUser(r.Context(), u)
	if errors.Is(err, store.ErrConflict) {
		// A concurrent first login created it.
		return s.directoryUserAgain(r.Context(), name)
	}
	if err != nil {
		return nil, err
	}
	s.audit(r, u, auditUserCreate, "user", fmt.Sprint(u.ID), map[string]any{"username": u.Username, "role": u.Role, "source": u.Source})
	return u, nil
}

func (s *Server) directoryUserAgain(ctx context.Context, name string) (*store.User, error) {
	u, err := s.store.UserByName(ctx, name)
	if err != nil {
		return nil, err
	}
	if u.Source != store.SourceLDAP || u.Disabled {
		return nil, errInvalidCredentials
	}
	return u, nil
}
