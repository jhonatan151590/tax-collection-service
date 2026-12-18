// Package migrations embeds the SQL migration files into the binary so the
// service can migrate itself on start-up without external tooling.
package migrations

import "embed"

// FS holds every *.sql migration in lexical order.
//
//go:embed *.sql
var FS embed.FS
