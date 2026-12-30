// Package vodka embeds the web interface files. It lives at the module
// root so the go:embed pattern can reach the top-level web/ directory.
package vodka

import "embed"

// WebFS holds web/index.html, app.js, messages.js and style.css.
//
//go:embed all:web
var WebFS embed.FS
