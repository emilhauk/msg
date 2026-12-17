package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/emilhauk/msg/internal/model"
)

const (
	MaxWebhooksPerRoom = 20
	webhookAvatarURL   = "/static/favicon.svg"
)

var ErrTooManyWebhooks = errors.New("store: room has too many webhooks")

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Store) CreateWebhook(ctx context.Context, roomID, name, createdByUserID string) (token string, err error) {
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM webhooks WHERE room_id = ?", roomID).Scan(&count); err != nil {
		return "", err
	}
	if count >= MaxWebhooksPerRoom {
		return "", ErrTooManyWebhooks
	}

	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token = hex.EncodeToString(b)

	err = s.tx(ctx, func(tx *sql.Tx) error {
		author, err := createUser(ctx, tx, model.User{Name: name, AvatarURL: webhookAvatarURL})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			"INSERT INTO webhooks (user_id, room_id, token_hash, created_by) VALUES (?, ?, ?, ?)",
			author.ID, roomID, tokenHash(token), createdByUserID)
		return err
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

func (s *Store) GetWebhookTarget(ctx context.Context, token string) (roomID string, author *model.User, err error) {
	var u model.User
	err = s.db.QueryRowContext(ctx,
		"SELECT w.room_id, u.id, u.name, u.avatar_url FROM webhooks w JOIN users u ON u.id = w.user_id WHERE w.token_hash = ?",
		tokenHash(token)).Scan(&roomID, &u.ID, &u.Name, &u.AvatarURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	return roomID, &u, nil
}

func (s *Store) GetRoomWebhooks(ctx context.Context, roomID string) ([]*model.User, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT u.id, u.name, u.avatar_url, '' FROM webhooks w JOIN users u ON u.id = w.user_id WHERE w.room_id = ? ORDER BY u.name", roomID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hooks := []*model.User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		hooks = append(hooks, u)
	}
	return hooks, rows.Err()
}

// DeleteWebhook deletes the webhook and its author user. The join on room_id
// is what keeps a webhook ID from another room, or a real user's ID, from
// deleting anything.
func (s *Store) DeleteWebhook(ctx context.Context, roomID, webhookID string) (found bool, err error) {
	if !validID(webhookID) {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx,
		"DELETE u FROM users u JOIN webhooks w ON w.user_id = u.id WHERE w.user_id = ? AND w.room_id = ?", webhookID, roomID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
