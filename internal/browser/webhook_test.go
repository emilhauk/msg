//go:build !short

package browser_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/emilhauk/msg/internal/model"
	"github.com/emilhauk/msg/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebhook_CreatePostDeleteFromPanel(t *testing.T) {
	t.Parallel()

	roomID := "room-webhook"
	ts := testutil.NewTestServer(t)
	ts.SeedRoom(t, model.Room{ID: roomID, Name: "Webhooks"})
	require.NoError(t, ts.Redis.CreateUser(context.Background(), alice))

	b := newBrowser(t)
	page := authPage(t, b, ts, alice, roomID)

	page.MustElement("#room-panel-toggle").MustClick()
	page.MustElement(`#room-panel form[hx-post$="/webhooks"] input[name="name"]`).MustInput("deploy-bot")
	page.MustElement(`#room-panel form[hx-post$="/webhooks"] button[type="submit"]`).MustClick()

	shown := page.MustElement("#panel-webhook-url").MustText()
	_, token, ok := strings.Cut(shown, "/hooks/")
	require.True(t, ok, "panel should show the webhook URL, got %q", shown)
	hookURL := ts.Server.URL + "/hooks/" + token

	resp, err := http.PostForm(hookURL, url.Values{"text": {"build passed"}})
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	msg := page.MustElementR(".message", "build passed")
	assert.Equal(t, "deploy-bot", msg.MustElement(".message__author").MustText())

	wait, handle := page.MustHandleDialog()
	go page.MustElement(`#room-panel button[hx-delete*="/webhooks/"]`).MustClick()
	wait()
	handle(true, "")
	page.MustWait(`() => !document.querySelector('#room-panel button[hx-delete*="/webhooks/"]')`)

	resp, err = http.PostForm(hookURL, url.Values{"text": {"too late"}})
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}
