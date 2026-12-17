// Package auth handles OAuth 2.0 login flows and session management.
package auth

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/emilhauk/msg/internal/model"
	redisclient "github.com/emilhauk/msg/internal/redis"
	"github.com/emilhauk/msg/internal/store"
)

// oauthIdentity holds the provider-scoped identity returned by an OAuth provider.
// It is an intermediate representation used only during the login flow; it is
// never stored directly as a model.User.
type oauthIdentity struct {
	// Provider is the OAuth provider name, e.g. "github".
	Provider string
	// ProviderUserID is the provider-scoped user ID, e.g. "12345678".
	ProviderUserID string
	// Name is the display name from the provider (used to seed a new user).
	Name string
	// AvatarURL is the avatar URL from the provider (used to seed a new user).
	AvatarURL string
	// Email is an address the provider has verified. It selects the user
	// when the provider account is new, so an unverified address must never
	// end up here.
	Email string
}

// Handler holds dependencies for OAuth and session handlers.
type Handler struct {
	Redis              *redisclient.Client
	Store              *store.Store
	SessionSecret      []byte
	BaseURL            string
	OpenRegistration   bool
	AllowList          []string // lowercased, trimmed email addresses
	GitHubClientID     string
	GitHubClientSecret string
	GoogleClientID     string
	GoogleClientSecret string

	AuthentikIssuer       string
	AuthentikClientID     string
	AuthentikClientSecret string
}

// secure reports whether cookies should be restricted to HTTPS connections.
func (h *Handler) secure() bool {
	return strings.HasPrefix(h.BaseURL, "https://")
}

// checkAccess reports whether the given email is permitted to log in.
// When OpenRegistration is true everyone is allowed; otherwise the email must
// appear in AllowList (case-insensitive).
func (h *Handler) checkAccess(email string) bool {
	if h.OpenRegistration {
		return true
	}
	email = strings.ToLower(strings.TrimSpace(email))
	for _, allowed := range h.AllowList {
		if allowed == email {
			return true
		}
	}
	return false
}

// HandleLogin initiates the OAuth flow for the given provider.
func (h *Handler) HandleLogin(w http.ResponseWriter, r *http.Request) {
	provider := r.PathValue("provider")

	var authURL string
	switch provider {
	case "github":
		if h.GitHubClientID == "" {
			http.Redirect(w, r, "/login?error=unsupported_provider", http.StatusFound)
			return
		}
		state, err := h.initOAuthState(w, r)
		if err != nil {
			return
		}
		redirectURI := h.BaseURL + "/auth/github/callback"
		authURL = fmt.Sprintf(
			"https://github.com/login/oauth/authorize?client_id=%s&redirect_uri=%s&scope=read%%3Auser+user%%3Aemail&state=%s",
			url.QueryEscape(h.GitHubClientID),
			url.QueryEscape(redirectURI),
			url.QueryEscape(state),
		)
	case "google":
		if h.GoogleClientID == "" {
			http.Redirect(w, r, "/login?error=unsupported_provider", http.StatusFound)
			return
		}
		state, err := h.initOAuthState(w, r)
		if err != nil {
			return
		}
		redirectURI := h.BaseURL + "/auth/google/callback"
		authURL = fmt.Sprintf(
			"https://accounts.google.com/o/oauth2/v2/auth?client_id=%s&redirect_uri=%s&response_type=code&scope=openid+email+profile&state=%s",
			url.QueryEscape(h.GoogleClientID),
			url.QueryEscape(redirectURI),
			url.QueryEscape(state),
		)
	case "authentik":
		if h.AuthentikClientID == "" {
			http.Redirect(w, r, "/login?error=unsupported_provider", http.StatusFound)
			return
		}
		cfg, err := discover(r.Context(), h.AuthentikIssuer)
		if err != nil {
			log.Warn().Err(err).Msg("authentik: discovery")
			http.Redirect(w, r, "/login?error=provider_unavailable", http.StatusFound)
			return
		}
		state, err := h.initOAuthState(w, r)
		if err != nil {
			return
		}
		authURL = cfg.AuthorizationEndpoint + "?" + url.Values{
			"client_id":     {h.AuthentikClientID},
			"redirect_uri":  {h.BaseURL + "/auth/authentik/callback"},
			"response_type": {"code"},
			"scope":         {"openid profile email"},
			"state":         {state},
		}.Encode()
	default:
		http.Redirect(w, r, "/login?error=unsupported_provider", http.StatusFound)
		return
	}
	http.Redirect(w, r, authURL, http.StatusFound)
}

// initOAuthState generates a CSRF state, stores it in Redis, sets the state
// cookie, and returns the state string. On error it writes an HTTP 500 and
// returns a non-nil error so the caller can return immediately.
func (h *Handler) initOAuthState(w http.ResponseWriter, r *http.Request) (string, error) {
	state, err := generateState()
	if err != nil {
		http.Error(w, "failed to generate state", http.StatusInternalServerError)
		return "", err
	}
	if err := h.Redis.SetOAuthState(r.Context(), state); err != nil {
		http.Error(w, "failed to store state", http.StatusInternalServerError)
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "oauth_state",
		Value:    state,
		Path:     "/",
		HttpOnly: true,
		Secure:   h.secure(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600, // 10 minutes
	})
	return state, nil
}

// HandleCallback handles the OAuth provider callback.
func (h *Handler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	provider := r.PathValue("provider")
	if provider != "github" && provider != "google" && (provider != "authentik" || h.AuthentikClientID == "") {
		http.Redirect(w, r, "/login?error=unsupported_provider", http.StatusFound)
		return
	}

	// Validate state to prevent CSRF.
	stateCookie, err := r.Cookie("oauth_state")
	if err != nil || stateCookie.Value == "" {
		http.Redirect(w, r, "/login?error=invalid_state", http.StatusFound)
		return
	}
	stateParam := r.URL.Query().Get("state")
	if stateParam == "" || stateParam != stateCookie.Value {
		http.Redirect(w, r, "/login?error=invalid_state", http.StatusFound)
		return
	}
	ok, err := h.Redis.ConsumeOAuthState(r.Context(), stateParam)
	if err != nil || !ok {
		http.Redirect(w, r, "/login?error=invalid_state", http.StatusFound)
		return
	}
	// Clear the state cookie.
	http.SetCookie(w, &http.Cookie{
		Name:     "oauth_state",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   h.secure(),
		MaxAge:   -1,
	})

	code := r.URL.Query().Get("code")
	if code == "" {
		http.Redirect(w, r, "/login?error=missing_code", http.StatusFound)
		return
	}

	var identity *oauthIdentity
	switch provider {
	case "github":
		accessToken, err := h.exchangeGitHubCode(r.Context(), code)
		if err != nil {
			http.Redirect(w, r, "/login?error=token_exchange", http.StatusFound)
			return
		}
		identity, err = h.fetchGitHubUser(r.Context(), accessToken)
		if err != nil {
			http.Redirect(w, r, "/login?error=fetch_user", http.StatusFound)
			return
		}
	case "google":
		accessToken, err := exchangeCode(r.Context(), "https://oauth2.googleapis.com/token",
			h.GoogleClientID, h.GoogleClientSecret, h.BaseURL+"/auth/google/callback", code)
		if err != nil {
			http.Redirect(w, r, "/login?error=token_exchange", http.StatusFound)
			return
		}
		identity, err = h.fetchGoogleUser(r.Context(), accessToken)
		if err != nil {
			http.Redirect(w, r, "/login?error=fetch_user", http.StatusFound)
			return
		}
	case "authentik":
		identity, err = h.fetchAuthentikUser(r.Context(), code)
		if err != nil {
			log.Warn().Err(err).Msg("authentik: login")
			http.Redirect(w, r, "/login?error=fetch_user", http.StatusFound)
			return
		}
	}

	if provider != "authentik" && !h.checkAccess(identity.Email) {
		http.Redirect(w, r, "/login?error=access_denied", http.StatusFound)
		return
	}

	// If the user is already logged in, this is a "connect provider" flow.
	if existingUser := h.resolveExistingSession(r); existingUser != nil {
		identityOwner, _ := h.Store.GetUserByAccount(r.Context(), identity.Provider, identity.ProviderUserID)
		if identityOwner != nil && identityOwner.ID != existingUser.ID {
			http.Redirect(w, r, "/?error=identity_taken", http.StatusFound)
			return
		}
		if identityOwner == nil {
			err := h.Store.LinkAccount(r.Context(), existingUser.ID, identity.Provider, identity.ProviderUserID, identity.Name, identity.AvatarURL)
			if errors.Is(err, store.ErrVendorLinked) || errors.Is(err, store.ErrAccountTaken) {
				http.Redirect(w, r, "/?error=identity_taken", http.StatusFound)
				return
			}
			if err != nil {
				http.Error(w, "failed to link identity", http.StatusInternalServerError)
				return
			}
		} else {
			_ = h.Store.MarkAccountAsserted(r.Context(), identity.Provider, identity.ProviderUserID, identity.Name, identity.AvatarURL)
		}
		http.Redirect(w, r, "/?settings=profile", http.StatusFound)
		return
	}

	err = h.createSession(r.Context(), w, identity)
	if errors.Is(err, store.ErrVendorLinked) {
		http.Redirect(w, r, "/login?error=account_conflict", http.StatusFound)
		return
	}
	if err != nil {
		log.Ctx(r.Context()).Error().Err(err).Str("provider", provider).Msg("login: create session")
		http.Error(w, "failed to create session", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusFound)
}

// resolveExistingSession checks if the request has a valid session cookie.
// Returns the user if logged in, nil otherwise. Used to detect the "connect
// provider" flow in HandleCallback.
func (h *Handler) resolveExistingSession(r *http.Request) *model.User {
	token, err := TokenFromRequest(r, h.SessionSecret)
	if err != nil {
		return nil
	}
	userID, _ := h.Redis.GetSession(r.Context(), token)
	user, _ := h.Store.GetUser(r.Context(), userID)
	return user
}

// HandleLogout deletes the session and clears the cookie.
func (h *Handler) HandleLogout(w http.ResponseWriter, r *http.Request) {
	token, err := TokenFromRequest(r, h.SessionSecret)
	if err == nil {
		_ = h.Redis.DeleteSession(r.Context(), token)
	}
	ClearCookie(w, h.secure())
	http.Redirect(w, r, "/login", http.StatusFound)
}

// createSession finds the user for a provider login, creating or linking as
// needed, and issues a signed session cookie.
func (h *Handler) createSession(ctx context.Context, w http.ResponseWriter, identity *oauthIdentity) error {
	user, err := h.resolveUser(ctx, identity)
	if err != nil {
		return err
	}

	signed, err := SignToken(h.SessionSecret)
	if err != nil {
		return err
	}
	token, err := VerifyToken(h.SessionSecret, signed)
	if err != nil {
		return err
	}
	if err := h.Redis.SetSession(ctx, token, user.ID); err != nil {
		return err
	}
	SetCookie(w, signed, h.secure())
	return nil
}

func (h *Handler) resolveUser(ctx context.Context, identity *oauthIdentity) (*model.User, error) {
	user, err := h.Store.GetUserByAccount(ctx, identity.Provider, identity.ProviderUserID)
	if err != nil {
		return nil, fmt.Errorf("look up account: %w", err)
	}
	if user != nil {
		_ = h.Store.MarkAccountAsserted(ctx, identity.Provider, identity.ProviderUserID, identity.Name, identity.AvatarURL)
		if user.Email == "" && identity.Email != "" {
			_ = h.Store.SetUserEmailIfEmpty(ctx, user.ID, identity.Email)
		}
		return user, nil
	}

	// ponytail: one retry covers a concurrent first login with the same email
	for attempt := 0; attempt < 2; attempt++ {
		byEmail, err := h.Store.GetUserByEmail(ctx, identity.Email)
		if err != nil {
			return nil, fmt.Errorf("look up email: %w", err)
		}
		if byEmail != nil {
			if err := h.Store.LinkAccount(ctx, byEmail.ID, identity.Provider, identity.ProviderUserID, identity.Name, identity.AvatarURL); err != nil {
				return nil, fmt.Errorf("link account: %w", err)
			}
			return byEmail, nil
		}
		user, err = h.Store.CreateUserWithAccount(ctx,
			model.User{Name: identity.Name, AvatarURL: identity.AvatarURL, Email: identity.Email},
			identity.Provider, identity.ProviderUserID, identity.Name, identity.AvatarURL)
		if errors.Is(err, store.ErrEmailTaken) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("create user: %w", err)
		}
		return user, nil
	}
	return nil, store.ErrEmailTaken
}

// exchangeGitHubCode exchanges an authorization code for an access token.
func (h *Handler) exchangeGitHubCode(ctx context.Context, code string) (string, error) {
	redirectURI := h.BaseURL + "/auth/github/callback"
	body := url.Values{
		"client_id":     {h.GitHubClientID},
		"client_secret": {h.GitHubClientSecret},
		"code":          {code},
		"redirect_uri":  {redirectURI},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://github.com/login/oauth/access_token",
		strings.NewReader(body.Encode()),
	)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var result struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.Error != "" {
		return "", fmt.Errorf("github: %s", result.Error)
	}
	if result.AccessToken == "" {
		return "", fmt.Errorf("github: empty access token")
	}
	return result.AccessToken, nil
}

// fetchGitHubUser retrieves the authenticated user's profile and primary
// verified email from the GitHub API, and returns it as an oauthIdentity.
func (h *Handler) fetchGitHubUser(ctx context.Context, accessToken string) (*oauthIdentity, error) {
	var ghUser struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		AvatarURL string `json:"avatar_url"`
	}
	if err := githubGet(ctx, accessToken, "https://api.github.com/user", &ghUser); err != nil {
		return nil, err
	}

	// Use the display name if set, fall back to the login handle.
	name := ghUser.Name
	if name == "" {
		name = ghUser.Login
	}

	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := githubGet(ctx, accessToken, "https://api.github.com/user/emails", &emails); err != nil {
		return nil, err
	}
	email := ""
	for _, e := range emails {
		if e.Primary && e.Verified {
			email = e.Email
			break
		}
	}

	return &oauthIdentity{
		Provider:       "github",
		ProviderUserID: fmt.Sprintf("%d", ghUser.ID),
		Name:           name,
		AvatarURL:      ghUser.AvatarURL,
		Email:          strings.ToLower(strings.TrimSpace(email)),
	}, nil
}

// githubGet performs an authenticated GET request to the GitHub API and
// JSON-decodes the response body into dst.
func githubGet(ctx context.Context, accessToken, apiURL string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("github API %s: %s", apiURL, string(b))
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

func exchangeCode(ctx context.Context, tokenURL, clientID, clientSecret, redirectURI, code string) (string, error) {
	body := url.Values{
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"grant_type":    {"authorization_code"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(body.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := oidcHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var result struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return "", err
	}
	if result.Error != "" {
		return "", fmt.Errorf("token endpoint: %s", result.Error)
	}
	if result.AccessToken == "" {
		return "", fmt.Errorf("token endpoint: empty access token")
	}
	return result.AccessToken, nil
}

func (h *Handler) fetchAuthentikUser(ctx context.Context, code string) (*oauthIdentity, error) {
	cfg, err := discover(ctx, h.AuthentikIssuer)
	if err != nil {
		return nil, err
	}
	accessToken, err := exchangeCode(ctx, cfg.TokenEndpoint,
		h.AuthentikClientID, h.AuthentikClientSecret, h.BaseURL+"/auth/authentik/callback", code)
	if err != nil {
		return nil, err
	}
	var u struct {
		Sub               string `json:"sub"`
		Name              string `json:"name"`
		PreferredUsername string `json:"preferred_username"`
		Picture           string `json:"picture"`
		Email             string `json:"email"`
		EmailVerified     bool   `json:"email_verified"`
	}
	if err := getJSON(ctx, cfg.UserinfoEndpoint, accessToken, &u); err != nil {
		return nil, err
	}
	if u.Sub == "" {
		return nil, fmt.Errorf("authentik: userinfo has no subject")
	}
	email := strings.ToLower(strings.TrimSpace(u.Email))
	if !u.EmailVerified || email == "" {
		return nil, fmt.Errorf("authentik: email not verified")
	}
	return &oauthIdentity{
		Provider:       "authentik",
		ProviderUserID: u.Sub,
		Name:           cmp.Or(u.Name, u.PreferredUsername),
		AvatarURL:      u.Picture,
		Email:          email,
	}, nil
}

// fetchGoogleUser retrieves the authenticated user's profile from the Google
// userinfo endpoint and returns it as an oauthIdentity.
func (h *Handler) fetchGoogleUser(ctx context.Context, accessToken string) (*oauthIdentity, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://www.googleapis.com/oauth2/v3/userinfo", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("google userinfo: %s", string(b))
	}

	var gUser struct {
		Sub           string `json:"sub"`
		Name          string `json:"name"`
		Picture       string `json:"picture"`
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&gUser); err != nil {
		return nil, err
	}
	if !gUser.EmailVerified {
		return nil, fmt.Errorf("google: email not verified")
	}

	return &oauthIdentity{
		Provider:       "google",
		ProviderUserID: gUser.Sub,
		Name:           gUser.Name,
		AvatarURL:      gUser.Picture,
		Email:          strings.ToLower(strings.TrimSpace(gUser.Email)),
	}, nil
}

// generateState returns a random hex string suitable for use as an OAuth CSRF state.
func generateState() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
