package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rodericliu/backup/internal/crypto"
	"github.com/rodericliu/backup/internal/store"
)

// Audit actions of personal API tokens. Uses of a token are not audited.
const (
	auditAPITokenCreate = "api_token_create"
	auditAPITokenDelete = "api_token_delete"
)

// apiTokenDays are the lifetimes a personal API token may have.
var apiTokenDays = []int{30, 90, 365}

const maxAPITokenNote = 200

type createAPITokenRequest struct {
	Note          string `json:"note"`
	ExpiresInDays int    `json:"expires_in_days"`
}

// APITokenResponse returns a new API token; the token itself is shown only
// once.
type APITokenResponse struct {
	store.APIToken
	Token string `json:"token"`
}

// listAPITokens returns the user's own tokens, or everyone's to
// administrators.
func (s *Server) listAPITokens(w http.ResponseWriter, r *http.Request) error {
	u := currentUser(r)
	owner := u.ID
	if u.IsAdmin() {
		owner = 0
	}
	tokens, err := s.store.APITokens(r.Context(), owner)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, tokens)
}

func (s *Server) createAPIToken(w http.ResponseWriter, r *http.Request) error {
	var req createAPITokenRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	note := strings.TrimSpace(req.Note)
	if note == "" || utf8.RuneCountInString(note) > maxAPITokenNote {
		return badRequest("note is required and must be at most %d characters", maxAPITokenNote)
	}
	if !slices.Contains(apiTokenDays, req.ExpiresInDays) {
		return badRequest("expires_in_days must be one of %v", apiTokenDays)
	}
	u, now := currentUser(r), s.now()
	token := crypto.NewToken(crypto.PrefixAPI)
	t := store.APIToken{
		UserID: u.ID, Username: u.Username, Note: note,
		CreatedAt: now, ExpiresAt: now.AddDate(0, 0, req.ExpiresInDays),
	}
	if err := s.store.CreateAPIToken(r.Context(), &t, crypto.HashToken(token)); err != nil {
		return err
	}
	s.audit(r, u, auditAPITokenCreate, "api_token", fmt.Sprint(t.ID),
		map[string]any{"note": t.Note, "expires_at": t.ExpiresAt})
	return writeJSON(w, http.StatusCreated, APITokenResponse{APIToken: t, Token: token})
}

// deleteAPIToken revokes a token. Users may revoke their own tokens,
// administrators anyone's; others' tokens are not found.
func (s *Server) deleteAPIToken(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	u := currentUser(r)
	t, err := s.store.APIToken(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && t.UserID != u.ID && !u.IsAdmin()) {
		return notFound("API token")
	}
	if err != nil {
		return err
	}
	if err := s.store.RevokeAPIToken(r.Context(), id, s.now()); errors.Is(err, store.ErrNotFound) {
		return notFound("API token")
	} else if err != nil {
		return err
	}
	s.audit(r, u, auditAPITokenDelete, "api_token", fmt.Sprint(id), map[string]any{"note": t.Note, "owner": t.Username})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

var errAPITokenInvalid = newError(http.StatusUnauthorized, "TOKEN_INVALID", "API token is invalid, expired or revoked")

// requireAPIToken authenticates a personal API token sent as
// "Authorization: Bearer bk_...". Tokens that are expired or revoked, or
// whose user is disabled, are refused with 401. It only guards the MCP
// endpoint: the web API accepts session cookies only.
func (s *Server) requireAPIToken(next handlerFunc) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !strings.HasPrefix(token, crypto.PrefixAPI) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			return errAPITokenInvalid
		}
		u, err := s.store.APITokenUser(r.Context(), crypto.HashToken(token), s.now())
		if errors.Is(err, store.ErrNotFound) {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			return errAPITokenInvalid
		}
		if err != nil {
			return err
		}
		return next(w, r.WithContext(context.WithValue(r.Context(), userKey, u)))
	}
}
