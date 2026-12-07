// Package web embeds the compiled frontend static assets for single-binary distribution.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var rawDist embed.FS

// DistFS returns the embedded frontend filesystem rooted at dist/,
// or nil when index.html has not been built yet.
func DistFS() fs.FS {
	sub, err := fs.Sub(rawDist, "dist")
	if err != nil {
		return nil
	}
	f, err := sub.Open("index.html")
	if err != nil {
		return nil
	}
	_ = f.Close()
	return sub
}
