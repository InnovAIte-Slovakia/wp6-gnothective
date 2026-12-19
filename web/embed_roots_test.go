package web

import (
	"io"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// TestTemplatesRootServesLayout proves the //go:embed all:templates directive
// actually pulled the chrome into the binary and mustTemplatesRoot exposed it
// under the stripped root internal/api's viewRenderer parses from. Without the
// layout the server would render every role-gated view as an empty page.
func TestTemplatesRootServesLayout(t *testing.T) {
	f, err := Templates.Open("layout.html")
	if err != nil {
		t.Fatalf(`Templates.Open("layout.html") via fs.Sub: %v`, err)
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read layout.html: %v", err)
	}
	body := string(raw)
	// The layout must define the shared "layout" template and carry the HTML
	// root document marker the child views invoke; neither is optional markup.
	if !strings.Contains(body, `{{ define "layout" }}`) {
		t.Fatal("layout.html does not define the shared \"layout\" template")
	}
	if !strings.Contains(body, "<html") {
		t.Fatal("layout.html is not an HTML document (missing <html> root)")
	}

	// Spot-check that the embedded tree is non-trivial: at least one child view
	// must be reachable through the same root the renderer uses.
	entries, err := fs.ReadDir(Templates, ".")
	if err != nil {
		t.Fatalf("read embedded templates dir: %v", err)
	}
	if len(entries) < 2 {
		t.Fatalf("embedded templates root holds %d files, expected layout + child views", len(entries))
	}
}

// TestMustSubRootsAndPanics pins both outcomes of the shared embed helper: a
// valid directory is rooted at the requested subpath, and a malformed embed
// root (fs.Sub validates the path before touching the tree) panics instead of
// silently mounting the wrong filesystem (fail-fast requirement).
func TestMustSubRootsAndPanics(t *testing.T) {
	mfs := fstest.MapFS{
		"assets/static/app.js": {Data: []byte("// asset")},
	}
	sub := mustSub(mfs, "assets/static", "static assets")
	entry, err := fs.ReadFile(sub, "app.js")
	if err != nil {
		t.Fatalf("mustSub-rooted read: %v", err)
	}
	if string(entry) != "// asset" {
		t.Fatalf("mustSub-rooted content = %q, want %q", entry, "// asset")
	}

	func() {
		defer func() {
			rec := recover()
			if rec == nil {
				t.Fatal("mustSub() did not panic for an invalid embed root path")
			}
			msg, ok := rec.(string)
			if !ok || !strings.Contains(msg, "../outside") {
				t.Fatalf("panic message %v does not name the invalid embed root", rec)
			}
		}()
		_ = mustSub(fstest.MapFS{}, "../outside", "static assets")
	}()
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
