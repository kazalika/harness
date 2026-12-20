package web

import (
	"embed"
	"io/fs"
)

//go:embed static
var embeddedStatic embed.FS

// StaticFS returns the embedded web/static filesystem rooted at static/.
func StaticFS() (fs.FS, error) {
	return fs.Sub(embeddedStatic, "static")
}
