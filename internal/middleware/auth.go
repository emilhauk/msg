package middleware

import (
	"context"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/emilhauk/msg/internal/auth"
	"github.com/emilhauk/msg/internal/model"
	redisclient "github.com/emilhauk/msg/internal/redis"
	"github.com/emilhauk/msg/internal/store"
)

type contextKey string

const UserContextKey contextKey = "user"

// RequireAuth validates the session cookie and injects the User into the request
// context. Unauthenticated requests are redirected to /login. On each
// authenticated request the cookie is re-set so that its attributes (e.g. the
// Secure flag) are kept up to date without forcing a re-login.
func RequireAuth(redis *redisclient.Client, st *store.Store, secret []byte, secure bool, bots *auth.BotVerifier) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && bots != nil {
				bot, err := bots.User(r.Context(), st, raw)
				if err != nil || bot == nil {
					log.Debug().Err(err).Msg("bot auth: rejected")
					w.Header().Set("WWW-Authenticate", "Bearer")
					http.Error(w, "invalid bearer token", http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), UserContextKey, bot)))
				return
			}
			user, err := resolveUser(r, redis, st, secret)
			if err != nil || user == nil {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			if c, err := r.Cookie("session"); err == nil {
				auth.SetCookie(w, c.Value, secure)
			}
			ctx := context.WithValue(r.Context(), UserContextKey, user)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// UserFromContext retrieves the authenticated user from the context. Returns nil
// if not present.
func UserFromContext(ctx context.Context) *model.User {
	u, _ := ctx.Value(UserContextKey).(*model.User)
	return u
}

func resolveUser(r *http.Request, redis *redisclient.Client, st *store.Store, secret []byte) (*model.User, error) {
	token, err := auth.TokenFromRequest(r, secret)
	if err != nil {
		return nil, err
	}
	userID, err := redis.GetSession(r.Context(), token)
	if err != nil || userID == "" {
		return nil, err
	}
	return st.GetUser(r.Context(), userID)
}
