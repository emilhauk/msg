package auth_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emilhauk/msg/internal/auth"
	"github.com/emilhauk/msg/internal/middleware"
	"github.com/emilhauk/msg/internal/model"
	"github.com/emilhauk/msg/internal/testutil"
)

type fakeIdP struct {
	issuer   string
	key      *rsa.PrivateKey
	userinfo map[string]any
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	idp := &fakeIdP{key: key}

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	idp.issuer = srv.URL + "/o/app/"

	mux.HandleFunc("GET /o/app/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 idp.issuer,
			"authorization_endpoint": srv.URL + "/o/authorize/",
			"token_endpoint":         srv.URL + "/o/token/",
			"userinfo_endpoint":      srv.URL + "/o/userinfo/",
			"jwks_uri":               srv.URL + "/o/app/jwks/",
		})
	})
	mux.HandleFunc("GET /o/app/jwks/", func(w http.ResponseWriter, r *http.Request) {
		pub := key.PublicKey
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA",
			"kid": "k1",
			"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /o/token/", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("code") != "good-code" || r.FormValue("client_secret") != "s3cret" {
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "at"})
	})
	mux.HandleFunc("GET /o/userinfo/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(idp.userinfo)
	})
	return idp
}

func (idp *fakeIdP) botClaims() jwt.MapClaims {
	return jwt.MapClaims{
		"iss":    idp.issuer,
		"aud":    "msg-bots",
		"sub":    "renovate-agent",
		"exp":    time.Now().Add(15 * time.Minute).Unix(),
		"groups": []string{"msg-bots"},
	}
}

func signRS256(t *testing.T, key *rsa.PrivateKey, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = "k1"
	raw, err := tok.SignedString(key)
	require.NoError(t, err)
	return raw
}

func newBotServer(t *testing.T, idp *fakeIdP) (*testutil.TestServer, *httptest.Server) {
	t.Helper()
	ts := testutil.NewTestServer(t)
	bots := &auth.BotVerifier{Issuer: idp.issuer, Audience: "msg-bots", Group: "msg-bots"}
	whoami := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := middleware.UserFromContext(r.Context())
		fmt.Fprintf(w, "%s %s", u.ID, u.Name)
	})
	srv := httptest.NewServer(middleware.RequireAuth(ts.Redis, ts.Store, ts.Secret, false, bots)(whoami))
	t.Cleanup(srv.Close)
	return ts, srv
}

func getWithBearer(t *testing.T, target, bearer string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", target, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := testutil.NoRedirectClient().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	buf := make([]byte, 256)
	n, _ := resp.Body.Read(buf)
	return resp.StatusCode, string(buf[:n])
}

func TestBotBearer_ValidTokenCreatesOneBotUser(t *testing.T) {
	idp := newFakeIdP(t)
	ts, srv := newBotServer(t, idp)
	token := signRS256(t, idp.key, idp.botClaims())

	status, first := getWithBearer(t, srv.URL, token)
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, first, " renovate-agent")

	status, second := getWithBearer(t, srv.URL, token)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, first, second, "the same bot user is reused")

	user, err := ts.Store.GetUserByAccount(context.Background(), "bot", "renovate-agent")
	require.NoError(t, err)
	require.NotNil(t, user)
	assert.Empty(t, user.Email)
}

func TestBotBearer_RejectsInvalidTokens(t *testing.T) {
	idp := newFakeIdP(t)
	_, srv := newBotServer(t, idp)
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	with := func(k string, v any) jwt.MapClaims {
		c := idp.botClaims()
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
		return c
	}
	hs256, err := jwt.NewWithClaims(jwt.SigningMethodHS256, idp.botClaims()).SignedString([]byte("secret"))
	require.NoError(t, err)

	cases := map[string]string{
		"wrong audience":   signRS256(t, idp.key, with("aud", "msg")),
		"wrong issuer":     signRS256(t, idp.key, with("iss", "https://evil.example/")),
		"missing group":    signRS256(t, idp.key, with("groups", []string{"msg-users"})),
		"no groups claim":  signRS256(t, idp.key, with("groups", nil)),
		"expired":          signRS256(t, idp.key, with("exp", time.Now().Add(-time.Hour).Unix())),
		"no expiry":        signRS256(t, idp.key, with("exp", nil)),
		"no subject":       signRS256(t, idp.key, with("sub", nil)),
		"wrong signer":     signRS256(t, otherKey, idp.botClaims()),
		"HS256":            hs256,
		"not a JWT":        "garbage",
		"alg none payload": "eyJhbGciOiJub25lIiwia2lkIjoiazEifQ.e30.",
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			req, _ := http.NewRequest("GET", srv.URL, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := testutil.NoRedirectClient().Do(req)
			require.NoError(t, err)
			resp.Body.Close()
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
			assert.Equal(t, "Bearer", resp.Header.Get("WWW-Authenticate"))
		})
	}
}

func TestBotBearer_NoHeaderFallsBackToCookieAuth(t *testing.T) {
	idp := newFakeIdP(t)
	_, srv := newBotServer(t, idp)

	status, _ := getWithBearer(t, srv.URL, "")
	assert.Equal(t, http.StatusFound, status)
}

func newAuthentikServer(t *testing.T, idp *fakeIdP) (*testutil.TestServer, *httptest.Server) {
	t.Helper()
	ts := testutil.NewTestServer(t)
	h := &auth.Handler{
		Redis:                 ts.Redis,
		Store:                 ts.Store,
		SessionSecret:         ts.Secret,
		BaseURL:               "http://msg.test",
		AuthentikClientID:     "msg",
		AuthentikClientSecret: "s3cret",
	}
	if idp != nil {
		h.AuthentikIssuer = idp.issuer
	} else {
		h.AuthentikClientID = ""
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/{provider}", h.HandleLogin)
	mux.HandleFunc("GET /auth/{provider}/callback", h.HandleCallback)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return ts, srv
}

func authentikCallback(t *testing.T, srv *httptest.Server, code string) *http.Response {
	t.Helper()
	client := testutil.NoRedirectClient()

	resp, err := client.Get(srv.URL + "/auth/authentik")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	loc, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "/o/authorize/", loc.Path)
	assert.Equal(t, "msg", loc.Query().Get("client_id"))
	assert.Equal(t, "http://msg.test/auth/authentik/callback", loc.Query().Get("redirect_uri"))
	state := loc.Query().Get("state")
	require.NotEmpty(t, state)

	req, _ := http.NewRequest("GET", srv.URL+"/auth/authentik/callback?"+url.Values{"state": {state}, "code": {code}}.Encode(), nil)
	for _, c := range resp.Cookies() {
		req.AddCookie(c)
	}
	resp, err = client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	return resp
}

func sessionCookie(resp *http.Response) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == "session" {
			return c
		}
	}
	return nil
}

func TestAuthentikLogin_SkipsAllowListAndStoresVerifiedEmail(t *testing.T) {
	idp := newFakeIdP(t)
	idp.userinfo = map[string]any{
		"sub": "sub-1", "preferred_username": "ada", "email": "Ada@Example.com", "email_verified": true,
	}
	ts, srv := newAuthentikServer(t, idp)

	resp := authentikCallback(t, srv, "good-code")

	require.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, "/", resp.Header.Get("Location"))
	require.NotNil(t, sessionCookie(resp), "expected a session cookie")

	user, err := ts.Store.GetUserByAccount(context.Background(), "authentik", "sub-1")
	require.NoError(t, err)
	require.NotNil(t, user)
	assert.Equal(t, "ada", user.Name)
	assert.Equal(t, "ada@example.com", user.Email)
}

func TestAuthentikLogin_UnverifiedEmailIsRefused(t *testing.T) {
	for name, userinfo := range map[string]map[string]any{
		"claim false":   {"sub": "sub-1", "preferred_username": "ada", "email": "victim@example.com", "email_verified": false},
		"claim missing": {"sub": "sub-1", "preferred_username": "ada", "email": "victim@example.com"},
		"no email":      {"sub": "sub-1", "preferred_username": "ada", "email_verified": true},
	} {
		t.Run(name, func(t *testing.T) {
			idp := newFakeIdP(t)
			idp.userinfo = userinfo
			ts, srv := newAuthentikServer(t, idp)
			victim, err := ts.Store.CreateUser(context.Background(), model.User{Name: "Victim", Email: "victim@example.com"})
			require.NoError(t, err)

			resp := authentikCallback(t, srv, "good-code")

			assert.Equal(t, "/login?error=fetch_user", resp.Header.Get("Location"))
			assert.Nil(t, sessionCookie(resp))
			accounts, err := ts.Store.GetAccounts(context.Background(), victim.ID)
			require.NoError(t, err)
			assert.Empty(t, accounts, "an unverified address must not attach to the user who holds it")
		})
	}
}

func TestAuthentikLogin_VerifiedEmailJoinsTheUserWhoHoldsIt(t *testing.T) {
	idp := newFakeIdP(t)
	idp.userinfo = map[string]any{
		"sub": "sub-1", "preferred_username": "ada", "email": "ada@example.com", "email_verified": true,
	}
	ts, srv := newAuthentikServer(t, idp)
	ctx := context.Background()
	existing, err := ts.Store.CreateUserWithAccount(ctx, model.User{Name: "Ada L", Email: "ada@example.com"}, "github", "42", "ada-gh", "")
	require.NoError(t, err)

	resp := authentikCallback(t, srv, "good-code")
	require.NotNil(t, sessionCookie(resp))

	user, err := ts.Store.GetUserByAccount(ctx, "authentik", "sub-1")
	require.NoError(t, err)
	require.NotNil(t, user)
	assert.Equal(t, existing.ID, user.ID)
	assert.Equal(t, "Ada L", user.Name, "the profile name is not replaced by the provider's")

	resp = authentikCallback(t, srv, "good-code")
	require.NotNil(t, sessionCookie(resp), "a second login finds the linked account")
	accounts, err := ts.Store.GetAccounts(ctx, existing.ID)
	require.NoError(t, err)
	assert.Len(t, accounts, 2)
}

func TestAuthentikLogin_SecondAccountAtTheSameProviderIsRefused(t *testing.T) {
	idp := newFakeIdP(t)
	idp.userinfo = map[string]any{
		"sub": "sub-new", "preferred_username": "ada", "email": "ada@example.com", "email_verified": true,
	}
	ts, srv := newAuthentikServer(t, idp)
	ctx := context.Background()
	existing, err := ts.Store.CreateUserWithAccount(ctx, model.User{Name: "ada", Email: "ada@example.com"}, "authentik", "sub-old", "ada", "")
	require.NoError(t, err)

	resp := authentikCallback(t, srv, "good-code")

	assert.Equal(t, "/login?error=account_conflict", resp.Header.Get("Location"))
	assert.Nil(t, sessionCookie(resp))
	accounts, _ := ts.Store.GetAccounts(ctx, existing.ID)
	assert.Len(t, accounts, 1)
}

func TestAuthentikLogin_FillsEmailOfAnAccountThatHasNone(t *testing.T) {
	idp := newFakeIdP(t)
	idp.userinfo = map[string]any{
		"sub": "sub-1", "preferred_username": "ada", "email": "ada@example.com", "email_verified": true,
	}
	ts, srv := newAuthentikServer(t, idp)
	ctx := context.Background()
	legacy, err := ts.Store.CreateUserWithAccount(ctx, model.User{Name: "ada"}, "authentik", "sub-1", "ada", "")
	require.NoError(t, err)

	authentikCallback(t, srv, "good-code")
	got, err := ts.Store.GetUser(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, "ada@example.com", got.Email)

	idp.userinfo["email"] = "changed@example.com"
	authentikCallback(t, srv, "good-code")
	got, _ = ts.Store.GetUser(ctx, legacy.ID)
	assert.Equal(t, "ada@example.com", got.Email, "a changed address at the provider does not replace the stored one")
}

func TestAuthentikLogin_BadCodeIsRejected(t *testing.T) {
	idp := newFakeIdP(t)
	_, srv := newAuthentikServer(t, idp)

	resp := authentikCallback(t, srv, "bad-code")

	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, "/login?error=fetch_user", resp.Header.Get("Location"))
	for _, c := range resp.Cookies() {
		assert.NotEqual(t, "session", c.Name)
	}
}

func TestAuthentikLogin_DisabledWhenUnconfigured(t *testing.T) {
	_, srv := newAuthentikServer(t, nil)
	client := testutil.NoRedirectClient()

	for _, path := range []string{"/auth/authentik", "/auth/authentik/callback?state=x&code=y"} {
		resp, err := client.Get(srv.URL + path)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, "/login?error=unsupported_provider", resp.Header.Get("Location"), path)
	}
}
