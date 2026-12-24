package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"nyx-drop/internal/auth"
)

type uploadSourceKey struct{}

// POST accepts either the long-lived API token or one fresh browser grant;
// PUT remains protected by requireUploadToken and cannot use a grant.
func requireUploadAuth(token string, grants *auth.GrantStore, now func() time.Time, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values := r.Header.Values("Authorization")
		if len(values) == 1 {
			scheme, credential, found := strings.Cut(values[0], " ")
			if found && strings.EqualFold(scheme, "Bearer") {
				credential = strings.TrimLeft(credential, " ")
				got := sha256.Sum256([]byte(credential))
				source := ""
				if token != "" && subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
					source = "api"
				} else if grants.Consume(credential, now()) {
					source = "web"
				}
				if source != "" {
					next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), uploadSourceKey{}, source)))
					return
				}
			}
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeAPIError(w, http.StatusUnauthorized, "invalid or expired upload credential")
	})
}

func (s *srv) uploadGrant(w http.ResponseWriter, r *http.Request) {
	// ServeMux also matches HEAD to GET; HEAD must not issue a credential.
	if r.Method == http.MethodHead {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	grant, expiry, err := s.grants.Issue(s.deps.Clock.Now())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, struct {
		Grant     string    `json:"grant"`
		ExpiresAt time.Time `json:"expires_at"`
	}{grant, expiry})
}
