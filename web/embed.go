// Package web owns the GUI presentation layer: vendored client assets
// (HTMX + its htmx-ext-sse extension + app.css) embedded into the binary, plus
// the server-rendered HTML templates. The GUI is a thin API
// client — HTMX is shipped inside the binary with NO node build and NO CDN
// references at runtime (internal environment). Alpine.js was intentionally
// removed in M7 P3 — zero x-* consumers existed.
// All business logic stays in internal/; this package contributes only static
// assets and markup skeletons (view data wiring lands in later tasks).
package web

import (
	"embed"
	"io/fs"
)

// assetsFS embeds the whole assets tree into the binary. The "all:" prefix is
// required so every nested file is included regardless of extension (a bare
// "assets" pattern would embed only files, skipping nothing here but future
// dotfiles/data files would be missed). Templates live under web/templates and
// are NOT part of this embed: they are parsed and rendered by internal/api
// (S3 wiring) and are intentionally kept out of the static mount.
//
//go:embed all:assets
var assetsFS embed.FS

// Assets is the filesystem root for the vendored static assets, with the
// leading "assets/static/" path segment stripped so entries resolve at the
// path the browser requests (e.g. /static/htmx.min.js). It is the single mount
// point the server exposes under /static (S3 route wiring).
//
// The sub is computed at init and fails fast on error: if fs.Sub cannot strip
// the prefix the embed directive never covered the directory — a build/mount
// defect, not an operational condition — so we panic rather than serve a silent
// 404 for every asset (fail-fast culture, mirroring internal/api's
// mustDocsuiRoot in internal/api/docs.go).
var Assets = mustAssetsRoot()

// mustAssetsRoot returns assets/static as an fs.FS, panicking if the embedded
// tree does not contain it. Kept unexported helper shape to match docs.go.
func mustAssetsRoot() fs.FS {
	return mustSub(assetsFS, "assets/static", "static assets")
}

// mustSub roots fsys at dir and panics when the directory is absent from the
// embedded tree. Shared by both embed roots (assets + templates): a missing
// root means the //go:embed directive never covered the directory - a
// build/mount defect, not an operational condition - so we fail fast instead
// of serving silent 404s or rendering empty pages (fail-fast culture).
func mustSub(fsys fs.FS, dir, what string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic("web: " + what + " not embedded (expected " + dir + " under go:embed): " + err.Error())
	}
	return sub
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
