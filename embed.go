// Package vodka embeds the web interface files. It lives at the module
// root so the go:embed pattern can reach the top-level web/ directory.
package vodka

import (
	"embed"
	"io/fs"
)

// The production interface files, listed explicitly so the test
// modules and package.json in web/ are not served. The app must work
// with no internet access and load nothing from a CDN (spec section
// 3); every file it needs is here.
//
//go:embed web/index.html web/style.css web/app.js web/messages.js web/urlstate.js web/selection.js
var webFiles embed.FS

// WebFS serves the interface files rooted at web/, so index.html is
// reachable at "/".
var WebFS fs.FS = mustSub(webFiles, "web")

func mustSub(f fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(f, dir)
	if err != nil {
		panic(err)
	}
	return sub
}
