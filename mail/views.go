package mail

import (
	"fmt"
	htmltemplate "html/template"
	"io/fs"
	"path"
	"strings"
	texttemplate "text/template"
)

// Views are an app's mail bodies: name.txt files run through text/template,
// name.html files through html/template, so HTML is always escaped. A file
// whose name starts with _ is a partial: every view of its kind can call
// the templates it defines, such as a layout. A view's name is its path
// without the extension, such as welcome or billing/receipt.
type Views struct {
	// text and html are the views by name.
	text map[string]*texttemplate.Template
	html map[string]*htmltemplate.Template
}

// Body is a mail's two bodies; either may be empty.
type Body struct {
	// Text is the text/plain body, and HTML the text/html body.
	Text, HTML string
}

// ParseViews parses every .txt and .html file in fsys, once, at startup. It
// fails on a file that does not read or parse. A view that uses a key its
// data lacks fails when it runs.
func ParseViews(fsys fs.FS) (*Views, error) {
	// Sort the files into views and partials, by kind.
	views, partials := map[string][]string{}, map[string][]string{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		ext := path.Ext(p)
		switch {
		case err != nil:
			return err
		case d.IsDir() || ext != ".txt" && ext != ".html":
		case strings.HasPrefix(path.Base(p), "_"):
			partials[ext] = append(partials[ext], p)
		default:
			views[ext] = append(views[ext], p)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("mail: views: %w", err)
	}

	// Parse each view with its kind's partials.
	v := &Views{text: map[string]*texttemplate.Template{}, html: map[string]*htmltemplate.Template{}}
	for _, p := range views[".txt"] {
		t := texttemplate.New("").Option("missingkey=error")
		for _, f := range append([]string{p}, partials[".txt"]...) {
			src, err := fs.ReadFile(fsys, f)
			if err == nil {
				_, err = t.New(f).Parse(string(src))
			}

			if err != nil {
				return nil, fmt.Errorf("mail: view %s: %w", f, err)
			}
		}

		v.text[strings.TrimSuffix(p, ".txt")] = t
	}

	for _, p := range views[".html"] {
		t := htmltemplate.New("").Option("missingkey=error")
		for _, f := range append([]string{p}, partials[".html"]...) {
			src, err := fs.ReadFile(fsys, f)
			if err == nil {
				_, err = t.New(f).Parse(string(src))
			}

			if err != nil {
				return nil, fmt.Errorf("mail: view %s: %w", f, err)
			}
		}

		v.html[strings.TrimSuffix(p, ".html")] = t
	}

	return v, nil
}

// Render runs the view name with data and returns its bodies. It fails when
// there is no view of that name, or a template fails.
func (v *Views) Render(name string, data any) (Body, error) {
	// Find the view's files.
	t, isText := v.text[name]
	h, isHTML := v.html[name]
	if !isText && !isHTML {
		return Body{}, fmt.Errorf("mail: no view %s", name)
	}

	// Run each.
	var b Body
	if isText {
		var out strings.Builder
		if err := t.ExecuteTemplate(&out, name+".txt", data); err != nil {
			return Body{}, fmt.Errorf("mail: view %s.txt: %w", name, err)
		}

		b.Text = out.String()
	}

	if isHTML {
		var out strings.Builder
		if err := h.ExecuteTemplate(&out, name+".html", data); err != nil {
			return Body{}, fmt.Errorf("mail: view %s.html: %w", name, err)
		}

		b.HTML = out.String()
	}

	return b, nil
}
