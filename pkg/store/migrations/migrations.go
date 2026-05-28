// Package migrations bundles the SQL migration files into the binary
// so the service is single-file deployable. Each .sql file is run in
// lexicographic order, exactly once per file name (tracked in the
// schema_migrations table the store creates).
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
