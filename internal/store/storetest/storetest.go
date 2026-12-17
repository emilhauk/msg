package storetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"io/fs"
	"net/url"
	"os"
	"path"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/emilhauk/msg/db"
	"github.com/emilhauk/msg/internal/store"
)

const DefaultURL = "mysql://root:test@127.0.0.1:3307/"

func New(t testing.TB) *store.Store {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = DefaultURL
	}
	cfg, err := store.ParseURL(base)
	if err != nil {
		t.Fatalf("storetest: %v", err)
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	name := "msgtest_" + hex.EncodeToString(b)

	cfg.DBName = ""
	cfg.MultiStatements = true
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatalf("storetest: %v", err)
	}
	admin := sql.OpenDB(connector)
	ctx := context.Background()
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name+"; USE "+name+"; "+schema(t)); err != nil {
		admin.Close()
		t.Fatalf("storetest: create database on %s (start it with `make test-db`): %v", cfg.Addr, err)
	}

	u, _ := url.Parse(base)
	u.Path = "/" + name
	s, err := store.Open(u.String())
	if err != nil {
		admin.Close()
		t.Fatalf("storetest: %v", err)
	}
	t.Cleanup(func() {
		s.Close()
		_, _ = admin.ExecContext(ctx, "DROP DATABASE "+name)
		admin.Close()
	})
	return s
}

func schema(t testing.TB) string {
	files, err := fs.Glob(db.Migrations, "migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("storetest: no migrations found: %v", err)
	}
	var b strings.Builder
	b.WriteString("CREATE TABLE schema_migrations (version VARCHAR(128) PRIMARY KEY);\n")
	for _, f := range files {
		raw, err := fs.ReadFile(db.Migrations, f)
		if err != nil {
			t.Fatalf("storetest: %v", err)
		}
		up, _, _ := strings.Cut(string(raw), "-- migrate:down")
		version, _, _ := strings.Cut(path.Base(f), "_")
		b.WriteString(strings.TrimRight(strings.TrimSpace(up), ";"))
		b.WriteString(";\nINSERT INTO schema_migrations VALUES ('" + version + "');\n")
	}
	return b.String()
}
