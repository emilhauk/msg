package store

import (
	"context"
	"fmt"
	"time"
)

type LegacyAccount struct {
	Vendor, Reference, Name, AvatarURL string
}

type LegacyUser struct {
	ID, Name, AvatarURL, Email string
	CreatedAt                  time.Time
	PasswordHash               string
	Accounts                   []LegacyAccount
	PushSubscriptions          map[string]string
}

type LegacyRoom struct {
	ID, Name, CreatedBy string
	CreatedAt           time.Time
	Access              []string
}

type LegacyWebhook struct {
	UserID, RoomID, TokenHash, CreatedBy string
	CreatedAt                            time.Time
}

type LegacyData struct {
	Users    []LegacyUser
	Rooms    []LegacyRoom
	Webhooks []LegacyWebhook
}

func (s *Store) IsEmpty(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM users) + (SELECT COUNT(*) FROM rooms)").Scan(&n)
	return n == 0, err
}

func (s *Store) ImportLegacy(ctx context.Context, data LegacyData, commit bool, beforeCommit func() error) (problems []string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	exec := func(what, query string, args ...any) error {
		_, err := tx.ExecContext(ctx, query, args...)
		if isDuplicate(err, "") {
			problems = append(problems, fmt.Sprintf("%s: %v", what, err))
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		return nil
	}

	for _, u := range data.Users {
		if err := exec(fmt.Sprintf("user %s (%q)", u.ID, u.Name),
			"INSERT INTO users (id, name, avatar_url, email, created_at) VALUES (?, ?, ?, NULLIF(?, ''), ?)",
			u.ID, u.Name, u.AvatarURL, u.Email, u.CreatedAt.UTC()); err != nil {
			return nil, err
		}
	}
	for _, u := range data.Users {
		if u.PasswordHash != "" {
			if err := exec("password of "+u.ID,
				"INSERT INTO password_credentials (user_id, password_hash, created_at) VALUES (?, ?, ?)",
				u.ID, u.PasswordHash, u.CreatedAt.UTC()); err != nil {
				return nil, err
			}
		}
		for _, a := range u.Accounts {
			if err := exec(fmt.Sprintf("%s account %q of user %s (%q)", a.Vendor, a.Reference, u.ID, u.Name),
				"INSERT INTO external_accounts (user_id, vendor, reference, name, avatar_url, created_at) VALUES (?, ?, ?, ?, ?, ?)",
				u.ID, a.Vendor, a.Reference, a.Name, a.AvatarURL, u.CreatedAt.UTC()); err != nil {
				return nil, err
			}
		}
		for endpoint, sub := range u.PushSubscriptions {
			if err := exec("push subscription of "+u.ID,
				"INSERT INTO push_subscriptions (user_id, endpoint_hash, endpoint, subscription) VALUES (?, ?, ?, ?)",
				u.ID, endpointHash(endpoint), endpoint, sub); err != nil {
				return nil, err
			}
		}
	}
	for _, r := range data.Rooms {
		if err := exec("room "+r.Name,
			"INSERT INTO rooms (id, name, created_by, created_at) VALUES (?, ?, NULLIF(?, ''), ?)",
			r.ID, r.Name, r.CreatedBy, r.CreatedAt.UTC()); err != nil {
			return nil, err
		}
		for _, userID := range r.Access {
			if err := exec("access to room "+r.Name,
				"INSERT INTO room_access (room_id, user_id, created_at) VALUES (?, ?, ?)",
				r.ID, userID, r.CreatedAt.UTC()); err != nil {
				return nil, err
			}
		}
	}
	for _, w := range data.Webhooks {
		if err := exec("webhook "+w.UserID,
			"INSERT INTO webhooks (user_id, room_id, token_hash, created_by, created_at) VALUES (?, ?, ?, NULLIF(?, ''), ?)",
			w.UserID, w.RoomID, w.TokenHash, w.CreatedBy, w.CreatedAt.UTC()); err != nil {
			return nil, err
		}
	}

	if len(problems) > 0 || !commit {
		return problems, nil
	}
	if beforeCommit != nil {
		if err := beforeCommit(); err != nil {
			return nil, err
		}
	}
	return nil, tx.Commit()
}
