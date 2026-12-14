package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emilhauk/msg/internal/store"
	"github.com/emilhauk/msg/internal/store/storetest"
)

const (
	alice    = "11111111-1111-4111-8111-111111111111"
	aliceDup = "22222222-2222-4222-8222-222222222222"
	bob      = "33333333-3333-4333-8333-333333333333"
	hook     = "44444444-4444-4444-8444-444444444444"
	ghost    = "55555555-5555-4555-8555-555555555555"
	token    = "raw-webhook-token"
)

func setup(t *testing.T) (*miniredis.Miniredis, *goredis.Client, *store.Store) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })
	return mr, rdb, storetest.New(t)
}

func seedLegacy(mr *miniredis.Miniredis) {
	mr.HSet("users:"+alice, "id", alice, "name", "Alice", "email", "alice@example.com", "avatar_url", "https://a/1.png", "created_at", "1000")
	mr.SAdd("users:"+alice+":identities", "github:1")
	mr.HSet("identities:github:1", "user_id", alice, "name", "alice-gh", "avatar_url", "https://gh/a.png")
	mr.HSet("users:"+alice+":push_subscriptions", "https://push/a", `{"k":1}`)

	mr.HSet("users:"+aliceDup, "id", aliceDup, "name", "Alice G", "email", "Alice@Example.com", "created_at", "2000")
	mr.SAdd("users:"+aliceDup+":identities", "google:g1")
	mr.Set("identities:google:g1", aliceDup)
	mr.Set("users:"+aliceDup+":password", "$2a$04$hash")
	mr.SAdd("users:"+aliceDup+":sessions", "t1")
	mr.HSet("sessions:t1", "id", aliceDup, "name", "Alice G")
	mr.Set("users:"+aliceDup+":last_room", "bemro")
	mr.Set("users:"+aliceDup+":rooms:bemro:last_active", "123")

	mr.HSet("users:"+bob, "id", bob, "name", "Bob", "created_at", "3000")
	mr.SAdd("users:"+bob+":identities", "authentik:sub-b")
	mr.HSet("identities:authentik:sub-b", "user_id", bob, "name", "bob", "avatar_url", "")
	mr.Set("users:"+bob+":last_room", "bemro")
	mr.Set("users:"+bob+":rooms:bemro:last_active", "5")
	mr.SAdd("users:"+bob+":sessions", "t2")
	mr.HSet("sessions:t2", "id", bob)

	mr.HSet("users:"+hook, "id", hook, "name", "deploy", "avatar_url", "/static/favicon.svg", "created_at", "4000")
	mr.SAdd("users:"+hook+":identities", "webhook:"+hook)
	mr.HSet("identities:webhook:"+hook, "user_id", hook)

	sum := sha256.Sum256([]byte(token))
	hookKey := "webhooks:" + hex.EncodeToString(sum[:])
	mr.HSet(hookKey, "id", hook, "room_id", "bemro", "created_by", aliceDup, "created_at", "4000")

	mr.ZAdd("rooms", 100, "bemro")
	mr.HSet("rooms:bemro", "id", "bemro", "name", "Project BEMRØ")
	mr.SAdd("rooms:bemro:access", alice, aliceDup, bob, ghost)
	mr.HSet("rooms:bemro:webhooks", hook, hookKey, bob, "webhooks:forged")
	mr.HSet("webhooks:forged", "id", bob, "room_id", "bemro")
	mr.ZAdd("rooms:bemro:members", 3, alice)
	mr.ZAdd("rooms:bemro:members", 5, aliceDup)
	mr.ZAdd("rooms:bemro:messages", 10, "m1")
	mr.ZAdd("rooms:bemro:messages", 20, "m2")
	mr.ZAdd("rooms:bemro:messages", 30, "expired")
	mr.HSet("messages:m1", "id", "m1", "room_id", "bemro", "user_id", aliceDup, "text", "hi", "created_at", "10")
	mr.HSet("messages:m2", "id", "m2", "room_id", "bemro", "user_id", bob, "text", "yo", "created_at", "20")
	mr.HSet("reactions:m2", "👍", "2", "🎉", "1")
	mr.HSet("reactions:m2:users", "👍\x00"+alice, "1", "👍\x00"+aliceDup, "1", "🎉\x00"+aliceDup, "1")
	mr.HSet("invites:inv", "room_id", "bemro", "created_by", bob)

	mr.ZAdd("rooms", 200, "ab12cd34")
	mr.HSet("rooms:ab12cd34", "id", "ab12cd34", "name", "Side", "created_by", bob)
	mr.SAdd("rooms:ab12cd34:access", bob)
}

func TestMigrate(t *testing.T) {
	mr, rdb, st := setup(t)
	seedLegacy(mr)
	ctx := context.Background()
	var out bytes.Buffer

	require.NoError(t, migrate(ctx, rdb, st, true, &out))
	empty, err := st.IsEmpty(ctx)
	require.NoError(t, err)
	assert.True(t, empty, "a dry run writes nothing to MariaDB")
	assert.True(t, mr.Exists("rooms:bemro:messages"), "a dry run leaves Redis alone")
	assert.Contains(t, out.String(), "merging")
	assert.Contains(t, out.String(), ghost)

	require.NoError(t, migrate(ctx, rdb, st, false, &out), out.String())

	user, err := st.GetUserByEmail(ctx, "alice@example.com")
	require.NoError(t, err)
	require.NotNil(t, user)
	assert.Equal(t, alice, user.ID, "the older account survives")
	assert.Equal(t, "Alice", user.Name)
	gone, _ := st.GetUser(ctx, aliceDup)
	assert.Nil(t, gone)
	accounts, _ := st.GetAccounts(ctx, alice)
	require.Len(t, accounts, 2)
	assert.Equal(t, "github", accounts[0].Provider)
	assert.Equal(t, "alice-gh", accounts[0].Name)
	assert.Equal(t, "google", accounts[1].Provider)
	hash, _ := st.GetUserPassword(ctx, alice)
	assert.Equal(t, "$2a$04$hash", hash)
	subs, _ := st.GetPushSubscriptions(ctx, alice)
	assert.Len(t, subs, 1)
	bobUser, _ := st.GetUserByAccount(ctx, "authentik", "sub-b")
	require.NotNil(t, bobUser)
	assert.Equal(t, bob, bobUser.ID)
	hookAccounts, _ := st.GetAccounts(ctx, hook)
	assert.Empty(t, hookAccounts, "a webhook is marked by its row, not by an account")

	rooms, err := st.GetAccessibleRooms(ctx, alice)
	require.NoError(t, err)
	require.Len(t, rooms, 1)
	room := rooms[0].ID
	_, err = uuid.Parse(room)
	require.NoError(t, err)
	assert.Equal(t, "Project BEMRØ", rooms[0].Name)
	n, _ := st.GetRoomAccessCount(ctx, room)
	assert.EqualValues(t, 2, n, "the merged account and the unknown user do not count")
	bobRooms, _ := st.GetAccessibleRooms(ctx, bob)
	assert.Len(t, bobRooms, 2)

	hooks, _ := st.GetRoomWebhooks(ctx, room)
	assert.Len(t, hooks, 1, "an entry that points at a real user is not imported as a webhook")

	hookRoom, author, err := st.GetWebhookTarget(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, author, "the webhook URL keeps working")
	assert.Equal(t, room, hookRoom)
	assert.Equal(t, "deploy", author.Name)

	assert.False(t, mr.Exists("rooms:bemro:messages"))
	ids, err := mr.ZMembers("rooms:" + room + ":messages")
	require.NoError(t, err)
	assert.Equal(t, []string{"m1", "m2", "expired"}, ids)
	assert.Equal(t, room, mr.HGet("messages:m1", "room_id"))
	assert.Equal(t, alice, mr.HGet("messages:m1", "user_id"))
	assert.Equal(t, bob, mr.HGet("messages:m2", "user_id"))
	assert.False(t, mr.Exists("messages:expired"), "an expired message is not recreated")

	assert.Equal(t, "1", mr.HGet("reactions:m2", "👍"), "a reaction both accounts made counts once")
	assert.Equal(t, "1", mr.HGet("reactions:m2", "🎉"))
	reactors, _ := mr.HKeys("reactions:m2:users")
	assert.ElementsMatch(t, []string{"👍\x00" + alice, "🎉\x00" + alice}, reactors)

	score, err := mr.ZScore("rooms:"+room+":members", alice)
	require.NoError(t, err)
	assert.EqualValues(t, 5, score)
	members, _ := mr.ZMembers("rooms:" + room + ":members")
	assert.Equal(t, []string{alice}, members)

	got, _ := mr.Get("users:" + alice + ":rooms:" + room + ":last_active")
	assert.Equal(t, "123", got)
	got, _ = mr.Get("users:" + bob + ":rooms:" + room + ":last_active")
	assert.Equal(t, "5", got)
	got, _ = mr.Get("users:" + bob + ":last_room")
	assert.Equal(t, room, got)
	assert.False(t, mr.Exists("users:"+aliceDup+":last_room"))
	assert.Equal(t, room, mr.HGet("invites:inv", "room_id"))
	assert.False(t, mr.Exists("sessions:t1"), "the merged account is signed out")
	assert.True(t, mr.Exists("sessions:t2"))

	out.Reset()
	require.NoError(t, migrate(ctx, rdb, st, false, &out))
	assert.Contains(t, out.String(), "already imported")
	bobRooms, _ = st.GetAccessibleRooms(ctx, bob)
	assert.Len(t, bobRooms, 2, "a second run imports nothing")
	assert.Equal(t, room, mr.HGet("messages:m1", "room_id"))

	require.NoError(t, cleanup(ctx, rdb, st, false, &out))
	for _, key := range []string{"users:" + alice, "users:" + aliceDup + ":password", "identities:github:1", "rooms", "rooms:bemro", "rooms:bemro:access", "rooms:bemro:webhooks", roomIDsKey} {
		assert.False(t, mr.Exists(key), key)
	}
	for _, key := range []string{"messages:m1", "rooms:" + room + ":messages", "sessions:t2", "users:" + bob + ":sessions", "users:" + bob + ":last_room", "invites:inv", "reactions:m2"} {
		assert.True(t, mr.Exists(key), key)
	}
}

func TestMigrate_ConflictWritesNothing(t *testing.T) {
	mr, rdb, st := setup(t)
	ctx := context.Background()
	for i, id := range []string{alice, aliceDup} {
		mr.HSet("users:"+id, "id", id, "name", []string{"Alice", "Alice G"}[i], "email", "alice@example.com", "created_at", []string{"1000", "2000"}[i])
		ref := []string{"1", "2"}[i]
		mr.SAdd("users:"+id+":identities", "github:"+ref)
		mr.HSet("identities:github:"+ref, "user_id", id)
	}
	mr.HSet("users:"+bob, "id", bob, "name", "ALICE", "created_at", "3000")
	mr.ZAdd("rooms", 100, "bemro")
	mr.HSet("rooms:bemro", "id", "bemro", "name", "Room")
	mr.ZAdd("rooms:bemro:messages", 10, "m1")

	var out bytes.Buffer
	err := migrate(ctx, rdb, st, false, &out)
	require.Error(t, err)
	assert.Contains(t, out.String(), "github account", "two accounts at one vendor cannot merge")
	assert.Contains(t, out.String(), `"ALICE"`, "names that collide under the new rule are reported")
	empty, _ := st.IsEmpty(ctx)
	assert.True(t, empty)
	assert.True(t, mr.Exists("rooms:bemro:messages"))
	assert.False(t, mr.Exists(roomIDsKey))

	assert.Error(t, cleanup(ctx, rdb, st, false, &out), "cleanup refuses to run before the import")
	assert.True(t, mr.Exists("users:"+alice))
}
