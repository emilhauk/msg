package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
)

const (
	connectAttempts = 5
	connectDelay    = 2 * time.Second
)

type Store struct {
	db *sql.DB
}

func Open(databaseURL string) (*Store, error) {
	cfg, err := ParseURL(databaseURL)
	if err != nil {
		return nil, err
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	db := sql.OpenDB(connector)

	var lastErr error
	for attempt := 1; attempt <= connectAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		lastErr = db.PingContext(ctx)
		cancel()
		if lastErr == nil {
			return &Store{db: db}, nil
		}
		if attempt < connectAttempts {
			log.Warn().Err(lastErr).Int("attempt", attempt).Msg("store: ping failed, retrying")
			time.Sleep(connectDelay)
		}
	}
	db.Close()
	return nil, fmt.Errorf("store: ping failed after %d attempts: %w", connectAttempts, lastErr)
}

func ParseURL(databaseURL string) (*mysql.Config, error) {
	u, err := url.Parse(databaseURL)
	if err != nil || u.Scheme != "mysql" || u.Host == "" {
		return nil, errors.New("store: DATABASE_URL must look like mysql://user:pass@host:3306/dbname")
	}
	addr := u.Host
	if u.Port() == "" {
		addr += ":3306"
	}
	cfg := mysql.NewConfig()
	cfg.User = u.User.Username()
	cfg.Passwd, _ = u.User.Password()
	cfg.Net = "tcp"
	cfg.Addr = addr
	cfg.DBName = strings.TrimPrefix(u.Path, "/")
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Params = map[string]string{"time_zone": "'+00:00'"}
	return cfg, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) CheckMigrations(ctx context.Context, migrations fs.FS) error {
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return fmt.Errorf("store: read schema_migrations (run `dbmate up`): %w", err)
	}
	defer rows.Close()
	applied := map[string]bool{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return err
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var missing []string
	for _, f := range files {
		name := strings.TrimPrefix(f, "migrations/")
		version, _, _ := strings.Cut(name, "_")
		if !applied[version] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("store: database is missing migrations %v (run `dbmate up`)", missing)
	}
	return nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *Store) tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// validID reports whether id is a UUID in canonical lowercase form. MariaDB
// matches a UUID column against any spelling of the same value, while Redis
// keys are built from the string as given.
func validID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id
}

func isDuplicate(err error, key string) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062 && (key == "" || strings.HasSuffix(me.Message, "for key '"+key+"'"))
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
