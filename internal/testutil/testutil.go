// Package testutil provides shared helpers for HTTP integration tests.
// All test packages are two levels deep under internal/, so the web templates
// are always reachable at "../../web" relative to the CWD set by `go test`.
package testutil

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"

	"github.com/emilhauk/msg/internal/auth"
	"github.com/emilhauk/msg/internal/handler"
	"github.com/emilhauk/msg/internal/middleware"
	"github.com/emilhauk/msg/internal/model"
	redisclient "github.com/emilhauk/msg/internal/redis"
	"github.com/emilhauk/msg/internal/storage"
	"github.com/emilhauk/msg/internal/store"
	"github.com/emilhauk/msg/internal/store/storetest"
	"github.com/emilhauk/msg/internal/tmpl"
	"github.com/emilhauk/msg/internal/webpush"
)

// testSecret is a fixed 32-byte signing secret used across all tests.
var testSecret = func() []byte {
	s := make([]byte, 32)
	for i := range s {
		s[i] = byte(i + 1)
	}
	return s
}()

func UUID(name string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String()
}

// TestServer wraps an httptest.Server with direct access to the underlying
// miniredis instance, redis client and MariaDB store for seeding and asserting state.
type TestServer struct {
	Server *httptest.Server
	Redis  *redisclient.Client
	Store  *store.Store
	MR     *miniredis.Miniredis
	Secret []byte
	S3     *storage.S3Client // non-nil; uses a fake endpoint for URL generation only
}

// NewTestServer creates a fully wired HTTP test server backed by an in-process
// miniredis and its own MariaDB database (see storetest). All resources are
// automatically cleaned up via t.Cleanup.
func NewTestServer(t *testing.T) *TestServer {
	return newTestServer(t, nil)
}

// NewTestServerWithPush creates a test server with a configured Web Push sender
// wired into MessagesHandler so that push dispatch tests can exercise the full flow.
func NewTestServerWithPush(t *testing.T, push *webpush.Sender) *TestServer {
	return newTestServer(t, push)
}

func newTestServer(t *testing.T, push *webpush.Sender) *TestServer {
	t.Helper()

	mr := miniredis.RunT(t)

	rc, err := redisclient.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatalf("testutil: connect to miniredis: %v", err)
	}
	t.Cleanup(func() { rc.Close() })

	st := storetest.New(t)

	// Templates are loaded from the "web/" directory. All test packages sit
	// two levels below the module root (internal/<pkg>/), so ../../web is always
	// the correct relative path regardless of which package's tests are running.
	webFS := os.DirFS("../../web")
	renderer, err := tmpl.New(webFS)
	if err != nil {
		t.Fatalf("testutil: parse templates: %v", err)
	}

	// S3 client with a fake endpoint — presign and URL helpers work locally
	// without a real S3 backend; only actual PUT/GET would fail.
	s3c, err := storage.NewS3Client(storage.Config{
		Endpoint:        "http://fake-s3:9000",
		Bucket:          "test-bucket",
		Region:          "us-east-1",
		AccessKeyID:     "testkey",
		SecretAccessKey: "testsecret",
	})
	if err != nil {
		t.Fatalf("testutil: create S3 client: %v", err)
	}

	mux := buildMux(rc, st, renderer, webFS, testSecret, push, s3c)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return &TestServer{
		Server: srv,
		Redis:  rc,
		Store:  st,
		MR:     mr,
		Secret: testSecret,
		S3:     s3c,
	}
}

// AuthCookie stores user (see SeedUser), creates a session for it and returns
// a signed cookie ready to attach to test requests. This avoids the login flow.
func (ts *TestServer) AuthCookie(t *testing.T, user model.User) *http.Cookie {
	t.Helper()
	ts.SeedUser(t, user)
	signed, err := auth.SignToken(ts.Secret)
	if err != nil {
		t.Fatalf("testutil: sign token: %v", err)
	}
	token, err := auth.VerifyToken(ts.Secret, signed)
	if err != nil {
		t.Fatalf("testutil: verify token: %v", err)
	}
	if err := ts.Redis.SetSession(context.Background(), token, user.ID); err != nil {
		t.Fatalf("testutil: set session: %v", err)
	}
	return &http.Cookie{Name: "session", Value: signed}
}

func (ts *TestServer) SeedUser(t *testing.T, user model.User) {
	t.Helper()
	ctx := context.Background()
	existing, err := ts.Store.GetUser(ctx, user.ID)
	if err != nil {
		t.Fatalf("testutil: seed user %q: %v", user.ID, err)
	}
	if existing == nil {
		created, err := ts.Store.CreateUser(ctx, user)
		if err != nil {
			t.Fatalf("testutil: seed user %q: %v", user.ID, err)
		}
		if user.Name != "" && created.Name != user.Name {
			t.Fatalf("testutil: seed user %q: name %q is taken", user.ID, user.Name)
		}
		return
	}
	if user.Name != "" && user.Name != existing.Name {
		if err := ts.Store.UpdateUserName(ctx, user.ID, user.Name); err != nil {
			t.Fatalf("testutil: seed user %q: %v", user.ID, err)
		}
	}
	if user.AvatarURL != "" && user.AvatarURL != existing.AvatarURL {
		if err := ts.Store.UpdateUserAvatar(ctx, user.ID, user.AvatarURL); err != nil {
			t.Fatalf("testutil: seed user %q: %v", user.ID, err)
		}
	}
	if user.Email != "" {
		if err := ts.Store.SetUserEmailIfEmpty(ctx, user.ID, user.Email); err != nil {
			t.Fatalf("testutil: seed user %q: %v", user.ID, err)
		}
	}
}

// SeedRoom inserts a room record. room.ID must be a UUID (see UUID).
func (ts *TestServer) SeedRoom(t *testing.T, room model.Room) {
	t.Helper()
	if err := ts.Store.SeedRoom(context.Background(), room); err != nil {
		t.Fatalf("testutil: seed room %q: %v", room.ID, err)
	}
}

func (ts *TestServer) GrantAccess(t *testing.T, roomID, userID string) {
	t.Helper()
	ctx := context.Background()
	if existing, _ := ts.Store.GetUser(ctx, userID); existing == nil {
		ts.SeedUser(t, model.User{ID: userID, Name: "user-" + userID})
	}
	if err := ts.Store.AddRoomAccess(ctx, roomID, userID); err != nil {
		t.Fatalf("testutil: grant access %q→%q: %v", userID, roomID, err)
	}
}

// buildMux mirrors the route wiring in main.go with password auth always
// enabled and optional integrations (S3) omitted.
// push may be nil — when non-nil it is wired into MessagesHandler for push dispatch tests.
func buildMux(rc *redisclient.Client, st *store.Store, renderer *tmpl.Renderer, webFS fs.FS, secret []byte, push *webpush.Sender, s3c *storage.S3Client) http.Handler {
	passwordHandler := &auth.PasswordHandler{
		Redis:            rc,
		Store:            st,
		SessionSecret:    secret,
		OpenRegistration: true, // no allow-list by default; tests can use a restricted server
	}
	roomsHandler := &handler.RoomsHandler{
		Redis:         rc,
		Store:         st,
		Renderer:      renderer,
		BaseURL:       "http://localhost",
		JoinApprovers: []string{"approver@example.com"},
	}
	messagesHandler := &handler.MessagesHandler{Redis: rc, Store: st, Renderer: renderer, Push: push}
	reactionsHandler := &handler.ReactionsHandler{Redis: rc, Store: st, Renderer: renderer}
	sseHandler := &handler.SSEHandler{Redis: rc, Store: st, Version: "test"}
	notificationsHandler := &handler.NotificationsHandler{
		Redis:          rc,
		Store:          st,
		Push:           push,
		VAPIDPublicKey: "test-vapid-public-key",
	}

	authMW := middleware.RequireAuth(rc, st, secret, false, nil)
	mux := http.NewServeMux()

	// Static assets — needed for browser tests (SW registration, etc.).
	staticFS, err := fs.Sub(webFS, "static")
	if err == nil {
		mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(staticFS)))
		mux.HandleFunc("GET /sw.js", func(w http.ResponseWriter, r *http.Request) {
			data, ferr := fs.ReadFile(staticFS, "sw.js")
			if ferr != nil {
				http.Error(w, "sw.js not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			w.Header().Set("Service-Worker-Allowed", "/")
			w.Header().Set("Cache-Control", "no-cache")
			w.Write(data) //nolint:errcheck
		})
	}

	mux.HandleFunc("POST /auth/password/login", passwordHandler.HandleLogin)

	mux.Handle("GET /", authMW(http.HandlerFunc(roomsHandler.HandleRoot)))
	mux.Handle("POST /rooms", authMW(http.HandlerFunc(roomsHandler.HandleCreate)))
	mux.Handle("GET /rooms/unread-counts", authMW(http.HandlerFunc(roomsHandler.HandleUnreadCounts)))
	mux.Handle("GET /rooms/{id}", authMW(http.HandlerFunc(roomsHandler.HandleRoom)))
	mux.Handle("GET /rooms/{id}/panel", authMW(http.HandlerFunc(roomsHandler.HandlePanel)))
	mux.Handle("POST /rooms/{id}/access", authMW(http.HandlerFunc(roomsHandler.HandleAddAccess)))
	mux.Handle("POST /rooms/{id}/invites", authMW(http.HandlerFunc(roomsHandler.HandleCreateInvite)))
	mux.Handle("GET /join/{token}", authMW(http.HandlerFunc(roomsHandler.HandleJoin)))
	mux.Handle("POST /rooms/{id}/webhooks", authMW(http.HandlerFunc(roomsHandler.HandleCreateWebhook)))
	mux.Handle("DELETE /rooms/{id}/webhooks/{webhookID}", authMW(http.HandlerFunc(roomsHandler.HandleDeleteWebhook)))
	mux.HandleFunc("POST /hooks/{token}", messagesHandler.HandleWebhook)
	mux.Handle("DELETE /rooms/{id}/leave", authMW(http.HandlerFunc(roomsHandler.HandleLeave)))
	mux.Handle("POST /rooms/{id}/messages", authMW(http.HandlerFunc(messagesHandler.HandlePost)))
	mux.Handle("GET /rooms/{id}/messages", authMW(http.HandlerFunc(messagesHandler.HandleHistory)))
	mux.Handle("GET /rooms/{id}/events", authMW(http.HandlerFunc(sseHandler.HandleSSE)))
	mux.Handle("DELETE /rooms/{id}/messages/{msgID}", authMW(http.HandlerFunc(messagesHandler.HandleDelete)))
	mux.Handle("PATCH /rooms/{id}/messages/{msgID}", authMW(http.HandlerFunc(messagesHandler.HandleEdit)))
	mux.Handle("POST /rooms/{id}/messages/{msgID}/reactions", authMW(http.HandlerFunc(reactionsHandler.HandleToggle)))
	mux.Handle("GET /rooms/{id}/members", authMW(http.HandlerFunc(notificationsHandler.HandleRoomMembers)))
	mux.Handle("POST /rooms/{id}/active", authMW(http.HandlerFunc(notificationsHandler.HandleRoomActive)))
	mux.Handle("POST /rooms/{id}/inactive", authMW(http.HandlerFunc(notificationsHandler.HandleRoomInactive)))
	mux.Handle("GET /user/events", authMW(http.HandlerFunc(sseHandler.HandleUserSSE)))

	// User profile routes.
	profileHandler := &handler.ProfileHandler{
		Redis:         rc,
		Store:         st,
		Renderer:      renderer,
		SessionSecret: secret,
		Secure:        false,
		GitHubEnabled: true,
		GoogleEnabled: true,
		S3:            s3c,
	}
	mux.Handle("GET /user/profile", authMW(http.HandlerFunc(profileHandler.HandleProfile)))
	mux.Handle("PATCH /user/profile", authMW(http.HandlerFunc(profileHandler.HandleUpdateName)))
	mux.Handle("PATCH /user/avatar", authMW(http.HandlerFunc(profileHandler.HandleUpdateAvatar)))
	mux.Handle("GET /user/avatar/upload-url", authMW(http.HandlerFunc(profileHandler.HandleAvatarUploadURL)))
	mux.Handle("POST /user/profile/delete", authMW(http.HandlerFunc(profileHandler.HandleDelete)))
	mux.Handle("POST /user/identities/{provider}/disconnect", authMW(http.HandlerFunc(profileHandler.HandleDisconnect)))

	// Push notification routes.
	mux.HandleFunc("GET /push/vapid-public-key", notificationsHandler.HandleVAPIDPublicKey)
	mux.Handle("POST /push/subscribe", authMW(http.HandlerFunc(notificationsHandler.HandleSubscribe)))
	mux.Handle("DELETE /push/subscribe", authMW(http.HandlerFunc(notificationsHandler.HandleUnsubscribe)))
	mux.Handle("GET /settings/mute", authMW(http.HandlerFunc(notificationsHandler.HandleGetMute)))
	mux.Handle("POST /settings/mute", authMW(http.HandlerFunc(notificationsHandler.HandleSetMute)))
	mux.Handle("DELETE /settings/mute", authMW(http.HandlerFunc(notificationsHandler.HandleClearMute)))

	return mux
}

// NoRedirectClient returns an *http.Client that does not follow redirects.
// Use this when testing login flows where you need to inspect the 302 Location header.
func NoRedirectClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
