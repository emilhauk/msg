package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emilhauk/msg/db"
	"github.com/emilhauk/msg/internal/model"
	"github.com/emilhauk/msg/internal/store"
	"github.com/emilhauk/msg/internal/store/storetest"
)

var ctx = context.Background()

func mustUser(t *testing.T, s *store.Store, name, email string) *model.User {
	t.Helper()
	u, err := s.CreateUser(ctx, model.User{Name: name, Email: email})
	require.NoError(t, err)
	return u
}

func TestCheckMigrations(t *testing.T) {
	s := storetest.New(t)
	require.NoError(t, s.CheckMigrations(ctx, db.Migrations))
}

func TestCreateUser_NameAndEmailUniqueness(t *testing.T) {
	s := storetest.New(t)

	first := mustUser(t, s, "Emil", "emil@example.com")
	assert.Equal(t, "Emil", first.Name)

	second := mustUser(t, s, "emil", "")
	assert.Equal(t, "emil1", second.Name, "case-insensitive collision gets a suffix")

	accented := mustUser(t, s, "Émil", "")
	assert.Equal(t, "Émil", accented.Name, "accents are distinct")

	_, err := s.CreateUser(ctx, model.User{Name: "Other", Email: "emil@example.com"})
	assert.ErrorIs(t, err, store.ErrEmailTaken)

	noEmailA := mustUser(t, s, "A", "")
	noEmailB := mustUser(t, s, "B", "")
	assert.NotEqual(t, noEmailA.ID, noEmailB.ID, "several users may have no email")

	long := mustUser(t, s, strings.Repeat("x", 300), "")
	assert.Len(t, []rune(long.Name), 80)

	assert.ErrorIs(t, s.UpdateUserName(ctx, second.ID, "EMIL"), store.ErrNameTaken)
	require.NoError(t, s.UpdateUserName(ctx, first.ID, "EMIL"), "a user may re-case its own name")

	got, err := s.GetUserByEmail(ctx, "emil@example.com")
	require.NoError(t, err)
	assert.Equal(t, first.ID, got.ID)
	assert.Equal(t, "EMIL", got.Name)

	for _, lookalike := range []string{"ｅmil@example.com", "em\u00adil@example.com", "emil@example.com ", "EMIL@example.com"} {
		got, err := s.GetUserByEmail(ctx, lookalike)
		require.NoError(t, err)
		assert.Nil(t, got, "%q must not select the account", lookalike)
	}
}

func TestSetUserEmailIfEmpty(t *testing.T) {
	s := storetest.New(t)
	holder := mustUser(t, s, "Holder", "taken@example.com")
	empty := mustUser(t, s, "Empty", "")

	require.NoError(t, s.SetUserEmailIfEmpty(ctx, empty.ID, "taken@example.com"))
	got, _ := s.GetUser(ctx, empty.ID)
	assert.Empty(t, got.Email, "an address held by another user is not taken over")

	require.NoError(t, s.SetUserEmailIfEmpty(ctx, empty.ID, "free@example.com"))
	require.NoError(t, s.SetUserEmailIfEmpty(ctx, holder.ID, "other@example.com"))
	got, _ = s.GetUser(ctx, empty.ID)
	assert.Equal(t, "free@example.com", got.Email)
	got, _ = s.GetUser(ctx, holder.ID)
	assert.Equal(t, "taken@example.com", got.Email, "an existing email is not replaced")
}

func TestAccounts(t *testing.T) {
	s := storetest.New(t)
	alice, err := s.CreateUserWithAccount(ctx, model.User{Name: "Alice"}, "github", "1", "alice-gh", "https://a/gh.png")
	require.NoError(t, err)
	bob := mustUser(t, s, "Bob", "")

	assert.ErrorIs(t, s.LinkAccount(ctx, bob.ID, "github", "1", "", ""), store.ErrAccountTaken)
	assert.ErrorIs(t, s.LinkAccount(ctx, alice.ID, "github", "2", "", ""), store.ErrVendorLinked)
	require.NoError(t, s.LinkAccount(ctx, alice.ID, "google", "g1", "Alice G", ""))

	got, err := s.GetUserByAccount(ctx, "github", "1")
	require.NoError(t, err)
	assert.Equal(t, alice.ID, got.ID)

	require.NoError(t, s.MarkAccountAsserted(ctx, "github", "1", "renamed", "https://a/new.png"))
	accounts, err := s.GetAccounts(ctx, alice.ID)
	require.NoError(t, err)
	require.Len(t, accounts, 2)
	assert.Equal(t, model.IdentityDetail{Provider: "github", ProviderUserID: "1", Name: "renamed", AvatarURL: "https://a/new.png"}, accounts[0])

	found, err := s.UnlinkAccount(ctx, alice.ID, "google")
	require.NoError(t, err)
	assert.True(t, found)

	require.NoError(t, s.DeleteUser(ctx, alice.ID))
	got, err = s.GetUserByAccount(ctx, "github", "1")
	require.NoError(t, err)
	assert.Nil(t, got, "accounts go with the user")
}

func TestCreateUserWithAccount_RollsBackUser(t *testing.T) {
	s := storetest.New(t)
	_, err := s.CreateUserWithAccount(ctx, model.User{Name: "First"}, "bot", "sub", "", "")
	require.NoError(t, err)
	_, err = s.CreateUserWithAccount(ctx, model.User{Name: "Second", Email: "second@example.com"}, "bot", "sub", "", "")
	require.ErrorIs(t, err, store.ErrAccountTaken)
	got, _ := s.GetUserByEmail(ctx, "second@example.com")
	assert.Nil(t, got)
}

func TestPassword(t *testing.T) {
	s := storetest.New(t)
	u := mustUser(t, s, "Pw", "pw@example.com")
	hash, err := s.GetUserPassword(ctx, u.ID)
	require.NoError(t, err)
	assert.Empty(t, hash)
	require.NoError(t, s.SetUserPassword(ctx, u.ID, "$2a$04$one"))
	require.NoError(t, s.SetUserPassword(ctx, u.ID, "$2a$04$two"))
	hash, _ = s.GetUserPassword(ctx, u.ID)
	assert.Equal(t, "$2a$04$two", hash)
	require.NoError(t, s.MarkPasswordAsserted(ctx, u.ID))
}

func TestRooms(t *testing.T) {
	s := storetest.New(t)
	alice := mustUser(t, s, "Alice", "")
	bob := mustUser(t, s, "Bob", "")
	carol := mustUser(t, s, "Carol", "")

	shared, err := s.CreateRoom(ctx, "Shared", alice.ID)
	require.NoError(t, err)
	require.NoError(t, s.AddRoomAccess(ctx, shared.ID, bob.ID))
	require.NoError(t, s.AddRoomAccess(ctx, shared.ID, bob.ID), "granting twice is fine")
	require.NoError(t, s.AddRoomAccess(ctx, shared.ID, carol.ID))
	private, err := s.CreateRoom(ctx, "Private", alice.ID)
	require.NoError(t, err)

	ok, _ := s.IsRoomAccessible(ctx, shared.ID, bob.ID)
	assert.True(t, ok)
	ok, _ = s.IsRoomAccessible(ctx, private.ID, bob.ID)
	assert.False(t, ok)
	ok, err = s.IsRoomAccessible(ctx, strings.ToUpper(shared.ID), bob.ID)
	require.NoError(t, err)
	assert.False(t, ok, "only the canonical spelling of an ID is accepted")
	room, err := s.GetRoom(ctx, "does-not-exist")
	require.NoError(t, err)
	assert.Nil(t, room)

	rooms, err := s.GetAccessibleRooms(ctx, alice.ID)
	require.NoError(t, err)
	require.Len(t, rooms, 2)
	direct := map[string]bool{rooms[0].ID: rooms[0].Direct, rooms[1].ID: rooms[1].Direct}
	assert.Equal(t, map[string]bool{shared.ID: false, private.ID: true}, direct)

	candidates, err := s.GetInviteCandidates(ctx, private.ID, alice.ID)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	assert.Equal(t, []string{"Bob", "Carol"}, []string{candidates[0].Name, candidates[1].Name})
	candidates, _ = s.GetInviteCandidates(ctx, shared.ID, alice.ID)
	assert.Empty(t, candidates)

	require.NoError(t, s.SavePushSubscription(ctx, bob.ID, "https://push/1", `{"v":1}`))
	members, err := s.GetRoomMembers(ctx, shared.ID)
	require.NoError(t, err)
	require.Len(t, members, 3)
	push := map[string]bool{}
	for _, m := range members {
		push[m.User.Name] = m.HasPush
	}
	assert.Equal(t, map[string]bool{"Alice": false, "Bob": true, "Carol": false}, push)

	require.NoError(t, s.DeleteUser(ctx, alice.ID))
	room, _ = s.GetRoom(ctx, shared.ID)
	assert.NotNil(t, room, "deleting the creator keeps the room")
	n, _ := s.GetRoomAccessCount(ctx, shared.ID)
	assert.EqualValues(t, 2, n)
}

func TestWebhooks(t *testing.T) {
	s := storetest.New(t)
	alice := mustUser(t, s, "Alice", "")
	room, _ := s.CreateRoom(ctx, "Room", alice.ID)
	other, _ := s.CreateRoom(ctx, "Other", alice.ID)

	token, err := s.CreateWebhook(ctx, room.ID, "Alice", alice.ID)
	require.NoError(t, err)
	roomID, author, err := s.GetWebhookTarget(ctx, token)
	require.NoError(t, err)
	assert.Equal(t, room.ID, roomID)
	assert.Equal(t, "Alice1", author.Name, "a taken name gets a suffix")

	_, unknown, err := s.GetWebhookTarget(ctx, "nope")
	require.NoError(t, err)
	assert.Nil(t, unknown)

	found, err := s.DeleteWebhook(ctx, other.ID, author.ID)
	require.NoError(t, err)
	assert.False(t, found, "a webhook is only deleted through its own room")
	found, _ = s.DeleteWebhook(ctx, room.ID, alice.ID)
	assert.False(t, found, "a real user's ID deletes nothing")
	stillThere, _ := s.GetUser(ctx, alice.ID)
	assert.NotNil(t, stillThere)

	require.NoError(t, s.DeleteUser(ctx, alice.ID))
	hooks, _ := s.GetRoomWebhooks(ctx, room.ID)
	assert.Len(t, hooks, 1, "deleting the creator keeps the webhook")

	found, err = s.DeleteWebhook(ctx, room.ID, author.ID)
	require.NoError(t, err)
	assert.True(t, found)
	gone, _ := s.GetUser(ctx, author.ID)
	assert.Nil(t, gone, "the author user goes with the webhook")

	bob := mustUser(t, s, "Bob", "")
	var last string
	for i := 0; i < store.MaxWebhooksPerRoom; i++ {
		last, err = s.CreateWebhook(ctx, room.ID, "hook", bob.ID)
		require.NoError(t, err)
	}
	_, err = s.CreateWebhook(ctx, room.ID, "hook", bob.ID)
	assert.ErrorIs(t, err, store.ErrTooManyWebhooks)

	_, author, _ = s.GetWebhookTarget(ctx, last)
	require.NotNil(t, author)
	require.NoError(t, s.DeleteRoom(ctx, room.ID))
	gone, _ = s.GetUser(ctx, author.ID)
	assert.Nil(t, gone, "deleting a room deletes its webhooks' author users")
}

func TestPushSubscriptions(t *testing.T) {
	s := storetest.New(t)
	u := mustUser(t, s, "U", "")
	endpoint := "https://push.example/" + strings.Repeat("e", 600)
	require.NoError(t, s.SavePushSubscription(ctx, u.ID, endpoint, `{"v":1}`))
	require.NoError(t, s.SavePushSubscription(ctx, u.ID, endpoint, `{"v":2}`))
	subs, err := s.GetPushSubscriptions(ctx, u.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{endpoint: `{"v":2}`}, subs)
	require.NoError(t, s.DeletePushSubscription(ctx, u.ID, endpoint))
	subs, _ = s.GetPushSubscriptions(ctx, u.ID)
	assert.Empty(t, subs)
}

func TestGetUsers_SkipsUnknownAndInvalid(t *testing.T) {
	s := storetest.New(t)
	u := mustUser(t, s, "U", "")
	users, err := s.GetUsers(ctx, []string{u.ID, uuid.New().String(), "not-a-uuid"})
	require.NoError(t, err)
	assert.Len(t, users, 1)
	assert.Equal(t, "U", users[u.ID].Name)
}
