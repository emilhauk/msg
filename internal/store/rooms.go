package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"

	"github.com/emilhauk/msg/internal/model"
)

type RoomMember struct {
	User    *model.User
	HasPush bool
}

func (s *Store) CreateRoom(ctx context.Context, name, createdByUserID string) (model.Room, error) {
	room := model.Room{ID: uuid.New().String(), Name: name}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO rooms (id, name, created_by) VALUES (?, ?, ?)", room.ID, name, createdByUserID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO room_access (room_id, user_id) VALUES (?, ?)", room.ID, createdByUserID)
		return err
	})
	return room, err
}

func (s *Store) SeedRoom(ctx context.Context, room model.Room) error {
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO rooms (id, name) VALUES (?, ?) ON DUPLICATE KEY UPDATE name = VALUES(name)", room.ID, room.Name)
	return err
}

func (s *Store) GetRoom(ctx context.Context, id string) (*model.Room, error) {
	if !validID(id) {
		return nil, nil
	}
	var room model.Room
	err := s.db.QueryRowContext(ctx, "SELECT id, name FROM rooms WHERE id = ?", id).Scan(&room.ID, &room.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &room, nil
}

func (s *Store) IsRoomAccessible(ctx context.Context, roomID, userID string) (bool, error) {
	if !validID(roomID) || !validID(userID) {
		return false, nil
	}
	var ok bool
	err := s.db.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM room_access WHERE room_id = ? AND user_id = ?)", roomID, userID).Scan(&ok)
	return ok, err
}

func (s *Store) AddRoomAccess(ctx context.Context, roomID, userID string) error {
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO room_access (room_id, user_id) VALUES (?, ?) ON DUPLICATE KEY UPDATE room_id = room_id", roomID, userID)
	return err
}

func (s *Store) RemoveRoomAccess(ctx context.Context, roomID, userID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM room_access WHERE room_id = ? AND user_id = ?", roomID, userID)
	return err
}

func (s *Store) GetRoomAccessCount(ctx context.Context, roomID string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM room_access WHERE room_id = ?", roomID).Scan(&n)
	return n, err
}

func (s *Store) GetRoomAccessList(ctx context.Context, roomID string) ([]string, error) {
	return s.ids(ctx, "SELECT user_id FROM room_access WHERE room_id = ? ORDER BY created_at, user_id", roomID)
}

func (s *Store) ids(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) GetRoomMembers(ctx context.Context, roomID string) ([]RoomMember, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT u.id, u.name, u.avatar_url,
		       EXISTS (SELECT 1 FROM push_subscriptions p WHERE p.user_id = u.id)
		FROM room_access a
		JOIN users u ON u.id = a.user_id
		WHERE a.room_id = ?
		ORDER BY a.created_at, u.id`, roomID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []RoomMember
	for rows.Next() {
		var u model.User
		var hasPush bool
		if err := rows.Scan(&u.ID, &u.Name, &u.AvatarURL, &hasPush); err != nil {
			return nil, err
		}
		members = append(members, RoomMember{User: &u, HasPush: hasPush})
	}
	return members, rows.Err()
}

func (s *Store) GetAccessibleRooms(ctx context.Context, userID string) ([]*model.Room, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.id, r.name, (SELECT COUNT(*) FROM room_access c WHERE c.room_id = r.id)
		FROM rooms r
		JOIN room_access a ON a.room_id = r.id
		WHERE a.user_id = ?
		ORDER BY r.created_at DESC, r.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rooms []*model.Room
	for rows.Next() {
		var room model.Room
		var members int
		if err := rows.Scan(&room.ID, &room.Name, &members); err != nil {
			return nil, err
		}
		// ponytail: direct = fewer than three members; add a room kind column if small groups need to stay groups
		room.Direct = members < 3
		rooms = append(rooms, &room)
	}
	return rooms, rows.Err()
}

func (s *Store) GetInviteCandidates(ctx context.Context, roomID, userID string) ([]*model.User, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT u.id, u.name, u.avatar_url, ''
		FROM room_access mine
		JOIN room_access theirs ON theirs.room_id = mine.room_id
		JOIN users u ON u.id = theirs.user_id
		WHERE mine.user_id = ?
		  AND mine.room_id <> ?
		  AND theirs.user_id <> ?
		  AND theirs.user_id NOT IN (SELECT user_id FROM room_access WHERE room_id = ?)
		ORDER BY u.name`, userID, roomID, userID, roomID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var users []*model.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

func (s *Store) DeleteRoom(ctx context.Context, roomID string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"DELETE u FROM users u JOIN webhooks w ON w.user_id = u.id WHERE w.room_id = ?", roomID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM rooms WHERE id = ?", roomID)
		return err
	})
}
