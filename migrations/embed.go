package migrations

import "embed"

// FS embeds all ordered SQL schema migrations (0001..0011) into the compiled binary.
//
//go:embed *.sql
var FS embed.FS
