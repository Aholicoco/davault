package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/davault/davault/internal/meta"
)

type ctxKey string

const userCtxKey ctxKey = "auth_user"

type tokenClaims struct {
	Username string `json:"u"`
	Role     string `json:"r"`
	Exp      int64  `json:"exp"`
}

func (s *Server) signToken(u *meta.User, ttl time.Duration) string {
	claims := tokenClaims{
		Username: u.Username,
		Role:     u.Role,
		Exp:      time.Now().Add(ttl).Unix(),
	}
	payload, _ := json.Marshal(claims)
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, s.sessionSecret)
	mac.Write([]byte(encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig
}

func (s *Server) verifyToken(tok string) (*tokenClaims, error) {
	parts := strings.SplitN(tok, ".", 2)
	if len(parts) != 2 {
		return nil, errors.New("malformed token")
	}
	mac := hmac.New(sha256.New, s.sessionSecret)
	mac.Write([]byte(parts[0]))
	expectedSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(parts[1]), []byte(expectedSig)) {
		return nil, errors.New("invalid signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, err
	}
	var claims tokenClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, err
	}
	if time.Now().Unix() > claims.Exp {
		return nil, errors.New("token expired")
	}
	return &claims, nil
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var user *meta.User
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
			claims, err := s.verifyToken(tok)
			if err == nil {
				u, uerr := s.store.GetUserByUsername(r.Context(), claims.Username)
				if uerr == nil {
					user = u
				}
			}
		} else if username, password, ok := r.BasicAuth(); ok {
			u, err := s.store.AuthenticateUser(r.Context(), username, password)
			if err == nil {
				user = u
			}
		} else if qTok := r.URL.Query().Get("token"); qTok != "" {
			claims, err := s.verifyToken(qTok)
			if err == nil {
				u, uerr := s.store.GetUserByUsername(r.Context(), claims.Username)
				if uerr == nil {
					user = u
				}
			}
		}
		if user == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		ctx := context.WithValue(r.Context(), userCtxKey, user)
		next(w, r.WithContext(ctx))
	}
}

func currentUser(ctx context.Context) *meta.User {
	u, _ := ctx.Value(userCtxKey).(*meta.User)
	return u
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	user, err := s.store.AuthenticateUser(r.Context(), strings.TrimSpace(req.Username), req.Password)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	token := s.signToken(user, 7*24*time.Hour)
	_ = s.store.AppendAuditLog(r.Context(), user.Username, "LOGIN", "", "web console")
	writeJSON(w, http.StatusOK, map[string]any{
		"token": token,
		"user":  user,
	})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"user":          u,
		"webdav_prefix": s.cfg.Server.WebDAVPrefix,
	})
}
