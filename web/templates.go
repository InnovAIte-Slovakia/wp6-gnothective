// Package web owns the GUI presentation layer: vendored client assets
// (HTMX + app.css) embedded into the binary, plus the
// server-rendered HTML templates. Per §2.7.5 the GUI is a thin API
// client — HTMX is shipped inside the binary with NO node build
// and NO CDN references at runtime (internal environment). All business logic
// stays in internal/; this package contributes only static assets and markup
// skeletons (view data wiring lands in later tasks requirements).
package web

import (
	"embed"
	"io/fs"
)

// templatesFS embeds the server-rendered HTML templates (layout + 5 skeleton
// views) into the binary. Separate from assetsFS (embed.go): templates are
// parsed and rendered by internal/api (S3 viewRenderer), NOT served as static
// files, so they live in their own embed root rather than under the /static
// mount. NO node build, NO CDN (§2.7.5).
//
//go:embed all:templates
var templatesFS embed.FS

// Templates is the filesystem root for the server-rendered HTML templates,
// with the leading "templates/" segment stripped so internal/api's viewRenderer
// can ParseFS them by base name (layout.html + one view per set). It is the
// template source the server renders for the 5 role-gated GUI views.
//
// The sub is computed at init and fails fast on error: if fs.Sub cannot strip
// the prefix the embed directive never covered the directory — a build/mount
// defect, not an operational condition — so we panic rather than render a silent
// empty page (fail-fast culture requirement, mirroring web.mustAssetsRoot and
// internal/api mustDocsuiRoot).
var Templates = mustTemplatesRoot()

func mustTemplatesRoot() fs.FS {
	return mustSub(templatesFS, "templates", "HTML templates")
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
