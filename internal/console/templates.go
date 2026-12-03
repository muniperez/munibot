package console

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// NavItem is a primary navigation entry shown in the layout.
type NavItem struct {
	Label string
	Path  string
}

// pageData is the data every page template receives. Page-specific data is
// available as .Data.
type pageData struct {
	CSRFToken string
	User      string
	Nav       []NavItem
	Data      any
}

type templates struct {
	mu    sync.RWMutex
	base  *template.Template
	pages map[string]*template.Template
	nav   []NavItem
}

func newTemplates() (*templates, error) {
	base, err := template.New("").ParseFS(templateFS, "templates/layout.html")
	if err != nil {
		return nil, fmt.Errorf("parse layout: %w", err)
	}
	t := &templates{base: base, pages: map[string]*template.Template{}}
	if err := t.add(templateFS, "templates/layout_*.html"); err != nil {
		return nil, err
	}
	return t, nil
}

// add parses each matching file as a page named by its base name without
// extension ("layout_home.html" is "layout_home"). Each page is parsed into
// its own clone of the layout, so pages may define "title" and "content"
// without colliding.
func (t *templates) add(fsys fs.FS, patterns ...string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, p := range patterns {
		files, err := fs.Glob(fsys, p)
		if err != nil {
			return fmt.Errorf("glob %q: %w", p, err)
		}
		for _, f := range files {
			name := strings.TrimSuffix(path.Base(f), path.Ext(f))
			clone, err := t.base.Clone()
			if err != nil {
				return fmt.Errorf("clone layout: %w", err)
			}
			if _, err := clone.ParseFS(fsys, f); err != nil {
				return fmt.Errorf("parse page %q: %w", f, err)
			}
			t.pages[name] = clone
		}
	}
	return nil
}

func (t *templates) addNav(n NavItem) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nav = append(t.nav, n)
}

// render executes the named page inside the layout. Output is buffered so a
// template error yields a clean 500 instead of a partial page.
func (t *templates) render(w http.ResponseWriter, r *http.Request, status int, name string, data any) error {
	t.mu.RLock()
	tmpl, ok := t.pages[name]
	nav := append([]NavItem(nil), t.nav...)
	t.mu.RUnlock()
	if !ok {
		return fmt.Errorf("unknown page template %q", name)
	}
	pd := pageData{Nav: nav, Data: data}
	if s, ok := SessionFrom(r.Context()); ok {
		pd.CSRFToken = s.CSRFToken
		pd.User = s.Identity.DisplayName
		if pd.User == "" {
			pd.User = s.Identity.LoginName
		}
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "layout", pd); err != nil {
		return fmt.Errorf("render %q: %w", name, err)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
	return nil
}
