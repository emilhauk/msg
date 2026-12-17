package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/emilhauk/msg/internal/store"
)

const (
	roomIDsKey = "migrate:room_ids"
	mergesKey  = "migrate:user_merges"
)

func main() {
	dryRun := flag.Bool("dry-run", false, "report what would happen and write nothing")
	flag.Parse()

	opts, err := goredis.ParseURL(cmp.Or(os.Getenv("REDIS_URL"), "redis://localhost:6379"))
	if err != nil {
		fatal(err)
	}
	rdb := goredis.NewClient(opts)
	defer rdb.Close()
	st, err := store.Open(cmp.Or(os.Getenv("DATABASE_URL"), "mysql://msg:msg@localhost:3306/msg"))
	if err != nil {
		fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	switch flag.Arg(0) {
	case "":
		err = migrate(ctx, rdb, st, *dryRun, os.Stdout)
	case "cleanup":
		err = cleanup(ctx, rdb, st, *dryRun, os.Stdout)
	default:
		err = fmt.Errorf("unknown command %q", flag.Arg(0))
	}
	if err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "migrate:", err)
	os.Exit(1)
}

type plan struct {
	data    store.LegacyData
	roomIDs map[string]string
	merges  map[string]string
	notes   []string
}

func migrate(ctx context.Context, rdb *goredis.Client, st *store.Store, dryRun bool, out io.Writer) error {
	empty, err := st.IsEmpty(ctx)
	if err != nil {
		return err
	}
	if !empty {
		roomIDs, err := rdb.HGetAll(ctx, roomIDsKey).Result()
		if err != nil {
			return err
		}
		merges, err := rdb.HGetAll(ctx, mergesKey).Result()
		if err != nil {
			return err
		}
		if len(roomIDs) == 0 {
			return errors.New("MariaDB already holds users or rooms and Redis has no saved room mapping; refusing to import twice")
		}
		fmt.Fprintln(out, "MariaDB is already imported; repeating the Redis rewrite from the saved mapping.")
		if dryRun {
			return nil
		}
		return rewriteRedis(ctx, rdb, roomIDs, merges)
	}

	p, err := readLegacy(ctx, rdb)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "users: %d, rooms: %d, webhooks: %d, merged accounts: %d\n",
		len(p.data.Users), len(p.data.Rooms), len(p.data.Webhooks), len(p.merges))
	for _, n := range p.notes {
		fmt.Fprintln(out, "note:", n)
	}

	problems, err := st.ImportLegacy(ctx, p.data, !dryRun, func() error {
		pipe := rdb.TxPipeline()
		pipe.Del(ctx, roomIDsKey, mergesKey)
		if len(p.roomIDs) > 0 {
			pipe.HSet(ctx, roomIDsKey, p.roomIDs)
		}
		if len(p.merges) > 0 {
			pipe.HSet(ctx, mergesKey, p.merges)
		}
		_, err := pipe.Exec(ctx)
		return err
	})
	if err != nil {
		return err
	}
	for _, problem := range problems {
		fmt.Fprintln(out, "conflict:", problem)
	}
	if len(problems) > 0 {
		return fmt.Errorf("%d conflicts; nothing was written. Fix them in Redis and run again", len(problems))
	}
	if dryRun {
		fmt.Fprintln(out, "dry run: nothing was written.")
		return nil
	}
	if err := rewriteRedis(ctx, rdb, p.roomIDs, p.merges); err != nil {
		return fmt.Errorf("MariaDB is imported but the Redis rewrite failed; run migrate again to repeat it: %w", err)
	}
	fmt.Fprintln(out, "done.")
	return nil
}

func scan(ctx context.Context, rdb *goredis.Client, pattern string) ([]string, error) {
	var keys []string
	iter := rdb.Scan(ctx, 0, pattern, 1000).Iterator()
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
	}
	slices.Sort(keys)
	return slices.Compact(keys), iter.Err()
}

func millis(s string) time.Time {
	ms, err := strconv.ParseInt(s, 10, 64)
	if err != nil || ms <= 0 {
		return time.Now()
	}
	return time.UnixMilli(ms)
}

func isUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

func readLegacy(ctx context.Context, rdb *goredis.Client) (*plan, error) {
	p := &plan{roomIDs: map[string]string{}, merges: map[string]string{}}

	userKeys, err := scan(ctx, rdb, "users:*")
	if err != nil {
		return nil, err
	}
	var users []*store.LegacyUser
	for _, key := range userKeys {
		id := strings.TrimPrefix(key, "users:")
		if strings.Contains(id, ":") {
			continue
		}
		vals, err := rdb.HGetAll(ctx, key).Result()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if !isUUID(id) {
			p.notes = append(p.notes, fmt.Sprintf("skipping user %q (%q): its ID is not a UUID", id, vals["name"]))
			continue
		}
		u := &store.LegacyUser{
			ID:        id,
			Name:      cmp.Or(vals["name"], "User-"+id[:8]),
			AvatarURL: vals["avatar_url"],
			Email:     strings.ToLower(strings.TrimSpace(vals["email"])),
			CreatedAt: millis(vals["created_at"]),
		}
		if u.PasswordHash, err = rdb.Get(ctx, key+":password").Result(); err != nil && !errors.Is(err, goredis.Nil) {
			return nil, err
		}
		if u.PushSubscriptions, err = rdb.HGetAll(ctx, key+":push_subscriptions").Result(); err != nil {
			return nil, err
		}
		identities, err := rdb.SMembers(ctx, key+":identities").Result()
		if err != nil {
			return nil, err
		}
		slices.Sort(identities)
		for _, identity := range identities {
			vendor, reference, ok := strings.Cut(identity, ":")
			if !ok || vendor == "webhook" {
				continue
			}
			profile, _ := rdb.HGetAll(ctx, "identities:"+identity).Result()
			u.Accounts = append(u.Accounts, store.LegacyAccount{
				Vendor: vendor, Reference: reference, Name: profile["name"], AvatarURL: profile["avatar_url"],
			})
		}
		users = append(users, u)
	}

	slices.SortFunc(users, func(a, b *store.LegacyUser) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	byEmail := map[string]*store.LegacyUser{}
	known := map[string]bool{}
	for _, u := range users {
		survivor := byEmail[u.Email]
		if u.Email == "" || survivor == nil {
			if u.Email != "" {
				byEmail[u.Email] = u
			}
			known[u.ID] = true
			continue
		}
		p.merges[u.ID] = survivor.ID
		p.notes = append(p.notes, fmt.Sprintf("merging %q (%s) into %q (%s): both have email %s",
			u.Name, u.ID, survivor.Name, survivor.ID, u.Email))
		survivor.Accounts = append(survivor.Accounts, u.Accounts...)
		survivor.PasswordHash = cmp.Or(survivor.PasswordHash, u.PasswordHash)
		for endpoint, sub := range u.PushSubscriptions {
			survivor.PushSubscriptions[endpoint] = sub
		}
	}
	for _, u := range users {
		if known[u.ID] {
			p.data.Users = append(p.data.Users, *u)
		}
	}
	resolve := func(userID string) string {
		userID = cmp.Or(p.merges[userID], userID)
		if !known[userID] {
			return ""
		}
		return userID
	}

	rooms, err := rdb.ZRangeWithScores(ctx, "rooms", 0, -1).Result()
	if err != nil {
		return nil, err
	}
	for _, z := range rooms {
		oldID := z.Member.(string)
		vals, err := rdb.HGetAll(ctx, "rooms:"+oldID).Result()
		if err != nil {
			return nil, err
		}
		room := store.LegacyRoom{
			ID:        uuid.New().String(),
			Name:      cmp.Or(vals["name"], oldID),
			CreatedBy: resolve(vals["created_by"]),
			CreatedAt: time.Unix(int64(z.Score), 0),
		}
		p.roomIDs[oldID] = room.ID
		access, err := rdb.SMembers(ctx, "rooms:"+oldID+":access").Result()
		if err != nil {
			return nil, err
		}
		slices.Sort(access)
		for _, userID := range access {
			resolved := resolve(userID)
			if resolved == "" {
				p.notes = append(p.notes, fmt.Sprintf("room %q: dropping access for unknown user %s", room.Name, userID))
				continue
			}
			if !slices.Contains(room.Access, resolved) {
				room.Access = append(room.Access, resolved)
			}
		}
		p.data.Rooms = append(p.data.Rooms, room)

		hooks, err := rdb.HGetAll(ctx, "rooms:"+oldID+":webhooks").Result()
		if err != nil {
			return nil, err
		}
		for webhookID, key := range hooks {
			isWebhook, err := rdb.SIsMember(ctx, "users:"+webhookID+":identities", "webhook:"+webhookID).Result()
			if err != nil {
				return nil, err
			}
			if !known[webhookID] || !isWebhook {
				p.notes = append(p.notes, fmt.Sprintf("room %q: skipping webhook %s, it has no webhook user", room.Name, webhookID))
				continue
			}
			hook, err := rdb.HGetAll(ctx, key).Result()
			if err != nil {
				return nil, err
			}
			p.data.Webhooks = append(p.data.Webhooks, store.LegacyWebhook{
				UserID:    webhookID,
				RoomID:    room.ID,
				TokenHash: strings.TrimPrefix(key, "webhooks:"),
				CreatedBy: resolve(hook["created_by"]),
				CreatedAt: millis(hook["created_at"]),
			})
		}
	}
	return p, nil
}

// rewriteRedis is safe to repeat: every step skips what is already done.
func rewriteRedis(ctx context.Context, rdb *goredis.Client, roomIDs, merges map[string]string) error {
	rename := func(from, to string) error {
		n, err := rdb.Exists(ctx, from).Result()
		if err != nil || n == 0 {
			return err
		}
		return rdb.Rename(ctx, from, to).Err()
	}

	for oldID, newID := range roomIDs {
		if err := rename("rooms:"+oldID+":messages", "rooms:"+newID+":messages"); err != nil {
			return err
		}
		if err := rename("rooms:"+oldID+":members", "rooms:"+newID+":members"); err != nil {
			return err
		}
		msgIDs, err := rdb.ZRange(ctx, "rooms:"+newID+":messages", 0, -1).Result()
		if err != nil {
			return err
		}
		for _, msgID := range msgIDs {
			vals, err := rdb.HMGet(ctx, "messages:"+msgID, "room_id", "user_id").Result()
			if err != nil {
				return err
			}
			if vals[0] == nil {
				continue
			}
			fields := []any{"room_id", newID}
			if author, _ := vals[1].(string); merges[author] != "" {
				fields = append(fields, "user_id", merges[author])
			}
			if err := rdb.HSet(ctx, "messages:"+msgID, fields...).Err(); err != nil {
				return err
			}
			if err := mergeReactions(ctx, rdb, msgID, merges); err != nil {
				return err
			}
		}
		members := "rooms:" + newID + ":members"
		for loser, survivor := range merges {
			score, err := rdb.ZScore(ctx, members, loser).Result()
			if errors.Is(err, goredis.Nil) {
				continue
			}
			if err != nil {
				return err
			}
			pipe := rdb.TxPipeline()
			pipe.ZAddGT(ctx, members, goredis.Z{Score: score, Member: survivor})
			pipe.ZRem(ctx, members, loser)
			if _, err := pipe.Exec(ctx); err != nil {
				return err
			}
		}
	}

	for _, kind := range []string{"last_active", "viewing"} {
		keys, err := scan(ctx, rdb, "users:*:rooms:*:"+kind)
		if err != nil {
			return err
		}
		for _, key := range keys {
			parts := strings.Split(key, ":")
			if len(parts) != 5 {
				continue
			}
			userID, roomID := parts[1], parts[3]
			target := "users:" + cmp.Or(merges[userID], userID) + ":rooms:" + cmp.Or(roomIDs[roomID], roomID) + ":" + kind
			if target == key {
				continue
			}
			moved, err := rdb.RenameNX(ctx, key, target).Result()
			if err != nil {
				return err
			}
			if !moved {
				if err := rdb.Del(ctx, key).Err(); err != nil {
					return err
				}
			}
		}
	}

	lastRooms, err := scan(ctx, rdb, "users:*:last_room")
	if err != nil {
		return err
	}
	for _, key := range lastRooms {
		userID := strings.Split(key, ":")[1]
		if merges[userID] != "" {
			if err := rdb.Del(ctx, key).Err(); err != nil {
				return err
			}
			continue
		}
		roomID, err := rdb.Get(ctx, key).Result()
		if err != nil {
			return err
		}
		if newID := roomIDs[roomID]; newID != "" {
			if err := rdb.Set(ctx, key, newID, 0).Err(); err != nil {
				return err
			}
		}
	}

	invites, err := scan(ctx, rdb, "invites:*")
	if err != nil {
		return err
	}
	for _, key := range invites {
		roomID, err := rdb.HGet(ctx, key, "room_id").Result()
		if err != nil {
			continue
		}
		if newID := roomIDs[roomID]; newID != "" {
			if err := rdb.HSet(ctx, key, "room_id", newID).Err(); err != nil {
				return err
			}
		}
	}

	for loser := range merges {
		tokens, err := rdb.SMembers(ctx, "users:"+loser+":sessions").Result()
		if err != nil {
			return err
		}
		keys := []string{"users:" + loser + ":sessions", "users:" + loser + ":mute_until"}
		for _, token := range tokens {
			keys = append(keys, "sessions:"+token)
		}
		if err := rdb.Del(ctx, keys...).Err(); err != nil {
			return err
		}
	}
	return nil
}

func mergeReactions(ctx context.Context, rdb *goredis.Client, msgID string, merges map[string]string) error {
	if len(merges) == 0 {
		return nil
	}
	usersKey := "reactions:" + msgID + ":users"
	fields, err := rdb.HKeys(ctx, usersKey).Result()
	if err != nil {
		return err
	}
	for _, field := range fields {
		sep := strings.LastIndexByte(field, 0)
		if sep < 0 {
			continue
		}
		emoji, userID := field[:sep], field[sep+1:]
		survivor := merges[userID]
		if survivor == "" {
			continue
		}
		added, err := rdb.HSetNX(ctx, usersKey, emoji+"\x00"+survivor, "1").Result()
		if err != nil {
			return err
		}
		if !added {
			if err := rdb.HIncrBy(ctx, "reactions:"+msgID, emoji, -1).Err(); err != nil {
				return err
			}
		}
		if err := rdb.HDel(ctx, usersKey, field).Err(); err != nil {
			return err
		}
	}
	return nil
}

func migrated(key string) bool {
	parts := strings.Split(key, ":")
	switch parts[0] {
	case "identities", "email_index", "name_index", "webhooks", "migrate":
		return true
	case "users":
		return len(parts) == 2 || (len(parts) == 3 && slices.Contains([]string{"identities", "password", "push_subscriptions"}, parts[2]))
	case "rooms":
		return len(parts) <= 2 || (len(parts) == 3 && slices.Contains([]string{"access", "webhooks"}, parts[2]))
	}
	return false
}

func cleanup(ctx context.Context, rdb *goredis.Client, st *store.Store, dryRun bool, out io.Writer) error {
	empty, err := st.IsEmpty(ctx)
	if err != nil {
		return err
	}
	if empty {
		return errors.New("MariaDB is empty; run migrate before cleanup")
	}
	keys, err := scan(ctx, rdb, "*")
	if err != nil {
		return err
	}
	keys = slices.DeleteFunc(keys, func(key string) bool { return !migrated(key) })
	if dryRun {
		fmt.Fprintf(out, "dry run: would delete %d keys.\n", len(keys))
		return nil
	}
	for chunk := range slices.Chunk(keys, 500) {
		if err := rdb.Del(ctx, chunk...).Err(); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "deleted %d keys.\n", len(keys))
	return nil
}
