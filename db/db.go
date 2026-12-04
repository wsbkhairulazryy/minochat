// Package db embeds the SQL migrations so the binary can migrate itself.
package db

import "embed"

// Migrations holds the files in db/migrations.
//
//go:embed migrations/*.sql
var Migrations embed.FS
