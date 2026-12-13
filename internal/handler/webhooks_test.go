package handler_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emilhauk/msg/internal/model"
	"github.com/emilhauk/msg/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var hookTokenRe = regexp.MustCompile(`http://localhost/hooks/([0-9a-f]{64})`)

func webhookServer(t *testing.T) (*testutil.TestServer, *http.Cookie) {
	t.Helper()
	ts := testutil.NewTestServer(t)
	ts.SeedRoom(t, model.Room{ID: testRoom, Name: "Test Room"})
	ts.GrantAccess(t, testRoom, alice.ID)
	return ts, ts.AuthCookie(t, alice)
}

func do(t *testing.T, method, target, contentType, body string, cookie *http.Cookie) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	require.NoError(t, err)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := testutil.NoRedirectClient().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, string(b)
}

const formType = "application/x-www-form-urlencoded"

func createWebhook(t *testing.T, ts *testutil.TestServer, cookie *http.Cookie, name string) (token, id string) {
	t.Helper()
	resp, body := do(t, "POST", ts.Server.URL+"/rooms/"+testRoom+"/webhooks", formType, url.Values{"name": {name}}.Encode(), cookie)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	m := hookTokenRe.FindStringSubmatch(body)
	require.NotNil(t, m, "create response must show the webhook URL")

	hooks, err := ts.Redis.GetRoomWebhooks(context.Background(), testRoom)
	require.NoError(t, err)
	for _, h := range hooks {
		if h.Name == name {
			return m[1], h.ID
		}
	}
	t.Fatalf("webhook %q not listed", name)
	return "", ""
}

func TestWebhook_PostForm(t *testing.T) {
	ts, cookie := webhookServer(t)
	token, id := createWebhook(t, ts, cookie, "deploy-bot")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sub := ts.Redis.Subscribe(ctx, testRoom)
	defer sub.Close()
	_, err := sub.Receive(ctx)
	require.NoError(t, err)

	resp, _ := do(t, "POST", ts.Server.URL+"/hooks/"+token, formType, url.Values{"text": {"build passed"}}.Encode(), nil)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)

	msg, err := sub.ReceiveMessage(ctx)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(msg.Payload, "msg:"))
	assert.Contains(t, msg.Payload, "build passed")
	assert.Contains(t, msg.Payload, "deploy-bot")

	msgs, err := ts.Redis.GetLatestMessages(ctx, testRoom, 10)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, id, msgs[0].UserID)

	member, err := ts.Redis.IsRoomAccessible(ctx, testRoom, id)
	require.NoError(t, err)
	assert.False(t, member, "webhook user must not be a room member")
}

func TestWebhook_PostJSON(t *testing.T) {
	ts, cookie := webhookServer(t)
	token, _ := createWebhook(t, ts, cookie, "deploy-bot")

	resp, _ := do(t, "POST", ts.Server.URL+"/hooks/"+token, "application/json; charset=utf-8", `{"text":"from json"}`, nil)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)

	msgs, err := ts.Redis.GetLatestMessages(context.Background(), testRoom, 10)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, "from json", msgs[0].Text)
}

func TestWebhook_ConcurrentPostsAllStored(t *testing.T) {
	ts, cookie := webhookServer(t)
	token, _ := createWebhook(t, ts, cookie, "deploy-bot")

	const posts = 20
	var wg sync.WaitGroup
	for i := range posts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.PostForm(ts.Server.URL+"/hooks/"+token, url.Values{"text": {fmt.Sprintf("post %d", i)}})
			if assert.NoError(t, err) {
				resp.Body.Close()
				assert.Equal(t, http.StatusNoContent, resp.StatusCode)
			}
		}()
	}
	wg.Wait()

	msgs, err := ts.Redis.GetLatestMessages(context.Background(), testRoom, 100)
	require.NoError(t, err)
	assert.Len(t, msgs, posts)
}

func TestWebhook_RejectedPosts(t *testing.T) {
	ts, cookie := webhookServer(t)
	token, _ := createWebhook(t, ts, cookie, "deploy-bot")
	hook := ts.Server.URL + "/hooks/" + token

	cases := []struct {
		name, target, contentType, body string
		want                            int
	}{
		{"unknown token", ts.Server.URL + "/hooks/" + strings.Repeat("0", 64), formType, "text=hi", http.StatusNotFound},
		{"empty text", hook, formType, "text=", http.StatusBadRequest},
		{"whitespace text", hook, formType, "text=+++", http.StatusBadRequest},
		{"text only in query", hook + "?text=hi", formType, "", http.StatusBadRequest},
		{"text too long", hook, formType, "text=" + strings.Repeat("a", 4001), http.StatusBadRequest},
		{"body too large", hook, formType, "text=" + strings.Repeat("a", 70<<10), http.StatusBadRequest},
		{"invalid JSON", hook, "application/json", `{"text":`, http.StatusBadRequest},
		{"JSON without text", hook, "application/json", `{}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := do(t, "POST", tc.target, tc.contentType, tc.body, nil)
			assert.Equal(t, tc.want, resp.StatusCode)
		})
	}

	msgs, err := ts.Redis.GetLatestMessages(context.Background(), testRoom, 10)
	require.NoError(t, err)
	assert.Empty(t, msgs)
}

func TestWebhook_GetIsNotRouted(t *testing.T) {
	ts, cookie := webhookServer(t)
	token, _ := createWebhook(t, ts, cookie, "deploy-bot")

	resp, body := do(t, "GET", ts.Server.URL+"/hooks/"+token, "", "", cookie)
	assert.NotEqual(t, http.StatusOK, resp.StatusCode)
	assert.NotContains(t, body, token)
}

func TestWebhook_Delete(t *testing.T) {
	ts, cookie := webhookServer(t)
	token, id := createWebhook(t, ts, cookie, "deploy-bot")

	resp, body := do(t, "DELETE", ts.Server.URL+"/rooms/"+testRoom+"/webhooks/"+id, "", "", cookie)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NotContains(t, body, "deploy-bot")

	resp, _ = do(t, "POST", ts.Server.URL+"/hooks/"+token, formType, "text=hi", nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	u, err := ts.Redis.GetUser(context.Background(), id)
	require.NoError(t, err)
	assert.Nil(t, u)

	resp, _ = do(t, "DELETE", ts.Server.URL+"/rooms/"+testRoom+"/webhooks/"+id, "", "", cookie)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestWebhook_DeleteCannotTargetOrdinaryUsers(t *testing.T) {
	ts, cookie := webhookServer(t)
	require.NoError(t, ts.Redis.CreateUser(context.Background(), bob))
	ts.GrantAccess(t, testRoom, bob.ID)

	resp, _ := do(t, "DELETE", ts.Server.URL+"/rooms/"+testRoom+"/webhooks/"+bob.ID, "", "", cookie)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	u, err := ts.Redis.GetUser(context.Background(), bob.ID)
	require.NoError(t, err)
	assert.NotNil(t, u)
}

func TestWebhook_NonMemberRefused(t *testing.T) {
	ts, cookie := webhookServer(t)
	token, id := createWebhook(t, ts, cookie, "deploy-bot")
	bobCookie := ts.AuthCookie(t, bob)

	resp, body := do(t, "POST", ts.Server.URL+"/rooms/"+testRoom+"/webhooks", formType, "name=evil", bobCookie)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.NotContains(t, body, "/hooks/")

	resp, _ = do(t, "DELETE", ts.Server.URL+"/rooms/"+testRoom+"/webhooks/"+id, "", "", bobCookie)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	ts.SeedRoom(t, model.Room{ID: "room2", Name: "Bob's Room"})
	ts.GrantAccess(t, "room2", bob.ID)
	resp, _ = do(t, "DELETE", ts.Server.URL+"/rooms/room2/webhooks/"+id, "", "", bobCookie)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	resp, _ = do(t, "POST", ts.Server.URL+"/rooms/"+testRoom+"/webhooks", formType, "name=anon", nil)
	assert.Equal(t, http.StatusFound, resp.StatusCode)

	resp, _ = do(t, "POST", ts.Server.URL+"/hooks/"+token, formType, "text=still+works", nil)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)

	hooks, err := ts.Redis.GetRoomWebhooks(context.Background(), testRoom)
	require.NoError(t, err)
	assert.Len(t, hooks, 1)
}

func TestWebhook_TokenStoredOnlyAsHash(t *testing.T) {
	ts, cookie := webhookServer(t)
	token, _ := createWebhook(t, ts, cookie, "deploy-bot")

	sum := sha256.Sum256([]byte(token))
	assert.True(t, ts.MR.Exists("webhooks:"+hex.EncodeToString(sum[:])))
	assert.NotContains(t, ts.MR.Dump(), token)
}

func TestWebhook_URLShownOnce(t *testing.T) {
	ts, cookie := webhookServer(t)
	createWebhook(t, ts, cookie, "deploy-bot")

	resp, body := do(t, "GET", ts.Server.URL+"/rooms/"+testRoom+"/panel", "", "", cookie)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, "deploy-bot")
	assert.NotContains(t, body, "http://localhost/hooks/")
}

func TestWebhook_NameValidation(t *testing.T) {
	ts, cookie := webhookServer(t)
	target := ts.Server.URL + "/rooms/" + testRoom + "/webhooks"

	resp, _ := do(t, "POST", target, formType, "name=+", cookie)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp, _ = do(t, "POST", target, formType, "name="+strings.Repeat("a", 51), cookie)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	require.NoError(t, ts.Redis.CreateUser(context.Background(), alice))
	createWebhook(t, ts, cookie, "Alice1")
	resp, body := do(t, "POST", target, formType, "name=alice", cookie)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, "alice2", "a taken name gets a numeric suffix")
}

func TestWebhook_RoomDeletionRemovesWebhooks(t *testing.T) {
	ts, cookie := webhookServer(t)
	token, id := createWebhook(t, ts, cookie, "deploy-bot")

	resp, _ := do(t, "DELETE", ts.Server.URL+"/rooms/"+testRoom+"/leave", "", "", cookie)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	resp, _ = do(t, "POST", ts.Server.URL+"/hooks/"+token, formType, "text=hi", nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	u, err := ts.Redis.GetUser(context.Background(), id)
	require.NoError(t, err)
	assert.Nil(t, u)
	assert.False(t, ts.MR.Exists("rooms:"+testRoom+":webhooks"))
}
