package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/google/uuid"

	"github.com/emilhauk/msg/internal/model"
)

var (
	ErrNameTaken    = errors.New("store: display name is taken")
	ErrEmailTaken   = errors.New("store: email belongs to another user")
	ErrVendorLinked = errors.New("store: user already has an account at this vendor")
	ErrAccountTaken = errors.New("store: external account belongs to another user")
)

const (
	userColumns = "id, name, avatar_url, COALESCE(email, '')"
	// Must match: db/migrations/20261214120000_initial.sql
	maxBaseNameRunes = 80
)

type scanner interface {
	Scan(dest ...any) error
}

func scanUser(row scanner) (*model.User, error) {
	var u model.User
	err := row.Scan(&u.ID, &u.Name, &u.AvatarURL, &u.Email)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Store) CreateUser(ctx context.Context, u model.User) (*model.User, error) {
	return createUser(ctx, s.db, u)
}

func createUser(ctx context.Context, db execer, u model.User) (*model.User, error) {
	if u.ID == "" {
		u.ID = uuid.New().String()
	}
	base := u.Name
	if base == "" {
		base = "User"
	}
	if r := []rune(base); len(r) > maxBaseNameRunes {
		base = string(r[:maxBaseNameRunes])
	}
	for i := 0; i <= 100; i++ {
		switch {
		case i == 0:
			u.Name = base
		case i < 100:
			u.Name = base + strconv.Itoa(i)
		default:
			u.Name = base + "-" + u.ID[:8]
		}
		_, err := db.ExecContext(ctx,
			"INSERT INTO users (id, name, avatar_url, email) VALUES (?, ?, ?, NULLIF(?, ''))",
			u.ID, u.Name, u.AvatarURL, u.Email)
		switch {
		case err == nil:
			return &u, nil
		case isDuplicate(err, "uni_name"):
			continue
		case isDuplicate(err, "uni_email"):
			return nil, ErrEmailTaken
		default:
			return nil, err
		}
	}
	return nil, ErrNameTaken
}

func (s *Store) CreateUserWithAccount(ctx context.Context, u model.User, vendor, reference, accountName, accountAvatar string) (*model.User, error) {
	var created *model.User
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		if created, err = createUser(ctx, tx, u); err != nil {
			return err
		}
		return linkAccount(ctx, tx, created.ID, vendor, reference, accountName, accountAvatar)
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

func (s *Store) GetUser(ctx context.Context, id string) (*model.User, error) {
	if !validID(id) {
		return nil, nil
	}
	return scanUser(s.db.QueryRowContext(ctx, "SELECT "+userColumns+" FROM users WHERE id = ?", id))
}

func (s *Store) GetUsers(ctx context.Context, ids []string) (map[string]*model.User, error) {
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		if validID(id) {
			args = append(args, id)
		}
	}
	users := make(map[string]*model.User, len(args))
	if len(args) == 0 {
		return users, nil
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+userColumns+" FROM users WHERE id IN ("+placeholders(len(args))+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users[u.ID] = u
	}
	return users, rows.Err()
}

func (s *Store) GetUserByEmail(ctx context.Context, email string) (*model.User, error) {
	if email == "" {
		return nil, nil
	}
	return scanUser(s.db.QueryRowContext(ctx, "SELECT "+userColumns+" FROM users WHERE email = ?", email))
}

func (s *Store) GetUserByAccount(ctx context.Context, vendor, reference string) (*model.User, error) {
	return scanUser(s.db.QueryRowContext(ctx,
		"SELECT u.id, u.name, u.avatar_url, COALESCE(u.email, '') FROM external_accounts a JOIN users u ON u.id = a.user_id WHERE a.vendor = ? AND a.reference = ?",
		vendor, reference))
}

func (s *Store) UpdateUserName(ctx context.Context, userID, name string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE users SET name = ? WHERE id = ?", name, userID)
	if isDuplicate(err, "uni_name") {
		return ErrNameTaken
	}
	return err
}

func (s *Store) UpdateUserAvatar(ctx context.Context, userID, avatarURL string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE users SET avatar_url = ? WHERE id = ?", avatarURL, userID)
	return err
}

func (s *Store) SetUserEmailIfEmpty(ctx context.Context, userID, email string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE users SET email = ? WHERE id = ? AND email IS NULL", email, userID)
	if isDuplicate(err, "uni_email") {
		return nil
	}
	return err
}

func (s *Store) DeleteUser(ctx context.Context, userID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM users WHERE id = ?", userID)
	return err
}

func (s *Store) SetUserPassword(ctx context.Context, userID, bcryptHash string) error {
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO password_credentials (user_id, password_hash) VALUES (?, ?) ON DUPLICATE KEY UPDATE password_hash = VALUES(password_hash)",
		userID, bcryptHash)
	return err
}

func (s *Store) GetUserPassword(ctx context.Context, userID string) (string, error) {
	var hash string
	err := s.db.QueryRowContext(ctx, "SELECT password_hash FROM password_credentials WHERE user_id = ?", userID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return hash, err
}

func (s *Store) MarkPasswordAsserted(ctx context.Context, userID string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE password_credentials SET last_asserted_at = UTC_TIMESTAMP(3) WHERE user_id = ?", userID)
	return err
}

func (s *Store) LinkAccount(ctx context.Context, userID, vendor, reference, name, avatarURL string) error {
	return linkAccount(ctx, s.db, userID, vendor, reference, name, avatarURL)
}

func linkAccount(ctx context.Context, db execer, userID, vendor, reference, name, avatarURL string) error {
	_, err := db.ExecContext(ctx,
		"INSERT INTO external_accounts (user_id, vendor, reference, name, avatar_url, last_asserted_at) VALUES (?, ?, ?, ?, ?, UTC_TIMESTAMP(3))",
		userID, vendor, reference, name, avatarURL)
	switch {
	case isDuplicate(err, "PRIMARY"):
		return ErrVendorLinked
	case isDuplicate(err, "uni_vendor_reference"):
		return ErrAccountTaken
	}
	return err
}

func (s *Store) MarkAccountAsserted(ctx context.Context, vendor, reference, name, avatarURL string) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE external_accounts SET name = ?, avatar_url = ?, last_asserted_at = UTC_TIMESTAMP(3) WHERE vendor = ? AND reference = ?",
		name, avatarURL, vendor, reference)
	return err
}

func (s *Store) GetAccounts(ctx context.Context, userID string) ([]model.IdentityDetail, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT vendor, reference, name, avatar_url FROM external_accounts WHERE user_id = ? ORDER BY vendor", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var accounts []model.IdentityDetail
	for rows.Next() {
		var a model.IdentityDetail
		if err := rows.Scan(&a.Provider, &a.ProviderUserID, &a.Name, &a.AvatarURL); err != nil {
			return nil, err
		}
		accounts = append(accounts, a)
	}
	return accounts, rows.Err()
}

func (s *Store) UnlinkAccount(ctx context.Context, userID, vendor string) (found bool, err error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM external_accounts WHERE user_id = ? AND vendor = ?", userID, vendor)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
