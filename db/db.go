package db

import "embed"

//go:embed migrations/*.sql
var Migrations embed.FS

//go:embed schema.sql
var Schema string
