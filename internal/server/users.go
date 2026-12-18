package server

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/rodericliu/backup/internal/crypto"
	"github.com/rodericliu/backup/internal/store"
)

// User management (PRD U-4), for administrators only. Administrators manage
// the platform; users only read.

// errLastAdmin rejects changes that would leave no enabled administrator.
var errLastAdmin = newError(http.StatusConflict, "LAST_ADMIN", "at least one enabled administrator must remain")

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) error {
	users, err := s.store.Users(r.Context())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, users)
}

type createUserRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	// Role defaults to user.
	Role string `json:"role,omitzero"`
}

// createUser adds a local user who must change the given password at first
// login.
func (s *Server) createUser(w http.ResponseWriter, r *http.Request) error {
	var req createUserRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if !usernameRE.MatchString(req.Username) {
		return badRequest("username must match %s", usernameRE)
	}
	if req.Role == "" {
		req.Role = store.UserRoleUser
	}
	if !store.ValidRole(req.Role) {
		return badRequest("role must be %s or %s", store.UserRoleAdmin, store.UserRoleUser)
	}
	if err := validatePassword(req.Password); err != nil {
		return err
	}
	hash, err := crypto.HashPassword(req.Password)
	if err != nil {
		return err
	}
	u := &store.User{Username: req.Username, PasswordHash: hash, Role: req.Role, Source: store.SourceLocal, MustChangePassword: true}
	if err := s.store.CreateUser(r.Context(), u); err != nil {
		return err
	}
	s.audit(r, currentUser(r), auditUserCreate, "user", fmt.Sprint(u.ID), map[string]any{"username": u.Username, "role": u.Role})
	return writeJSON(w, http.StatusCreated, u)
}

type updateUserRequest struct {
	Disabled *bool   `json:"disabled,omitzero"`
	Role     *string `json:"role,omitzero"`
}

// updateUser enables or disables a user and changes its role. Nobody may
// disable or demote themselves, and an enabled administrator must remain.
func (s *Server) updateUser(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req updateUserRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	me := currentUser(r)
	if req.Role != nil {
		if !store.ValidRole(*req.Role) {
			return badRequest("role must be %s or %s", store.UserRoleAdmin, store.UserRoleUser)
		}
		if id == me.ID && *req.Role != store.UserRoleAdmin {
			return badRequest("you cannot change your own role")
		}
	}
	if req.Disabled != nil && *req.Disabled && id == me.ID {
		return badRequest("you cannot disable yourself")
	}
	old, err := s.store.User(r.Context(), id)
	if err != nil {
		return err
	}
	if req.Role != nil || req.Disabled != nil {
		err := s.store.SetUserAccess(r.Context(), id, store.UserAccess{Role: req.Role, Disabled: req.Disabled})
		if errors.Is(err, store.ErrLastAdmin) {
			return errLastAdmin
		}
		if err != nil {
			return err
		}
	}
	if req.Disabled != nil {
		action := auditUserEnable
		if *req.Disabled {
			action = auditUserDisable
			if err := s.store.DeleteUserSessions(r.Context(), id, ""); err != nil {
				return err
			}
		}
		s.audit(r, me, action, "user", fmt.Sprint(id), nil)
	}
	if req.Role != nil && *req.Role != old.Role {
		s.audit(r, me, auditUserRoleChange, "user", fmt.Sprint(id), map[string]any{"username": old.Username, "from": old.Role, "to": *req.Role})
	}
	u, err := s.store.User(r.Context(), id)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, u)
}

type resetPasswordRequest struct {
	Password string `json:"password"`
}

// resetPassword sets a temporary password that must be changed at the next
// login and signs the user out everywhere. Directory users have no password
// here.
func (s *Server) resetPassword(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req resetPasswordRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	u, err := s.store.User(r.Context(), id)
	if err != nil {
		return err
	}
	if u.Source != store.SourceLocal {
		return errDirectoryPassword
	}
	if err := s.setPassword(r.Context(), id, req.Password, true); err != nil {
		return err
	}
	if err := s.store.DeleteUserSessions(r.Context(), id, ""); err != nil {
		return err
	}
	s.audit(r, currentUser(r), auditUserResetPassword, "user", fmt.Sprint(id), nil)
	w.WriteHeader(http.StatusNoContent)
	return nil
}
