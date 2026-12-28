package page

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"net/url"
	"os"
	"strings"

	"go.vel.build/velocity/internal/jsonwire"
)

// metafile is the part of a Bun build metafile the asset tags come from.
type metafile struct {
	Outputs map[string]output `json:"outputs"`
}

// output is one built file of a metafile.
type output struct {
	Imports []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	} `json:"imports"`
	EntryPoint string `json:"entryPoint"`
	CSSBundle  string `json:"cssBundle"`
}

// readManifest returns the asset tags of cfg.Entry and a hash of the
// metafile, or nothing when cfg.Manifest is empty.
func readManifest(cfg Config) ([]piece, string, error) {
	if cfg.Manifest == "" {
		return nil, "", nil
	}

	if cfg.Entry == "" {
		return nil, "", errors.New("page: Entry is empty and Manifest is set")
	}

	// Read and decode the metafile.
	read := os.ReadFile
	if cfg.FS != nil {
		read = func(name string) ([]byte, error) { return fs.ReadFile(cfg.FS, name) }
	}

	data, err := read(cfg.Manifest)
	if err != nil {
		return nil, "", fmt.Errorf("page: Manifest: %w", err)
	}

	var m metafile
	if err := jsonwire.Unmarshal(data, &m); err != nil {
		return nil, "", fmt.Errorf("page: Manifest %s: %w", cfg.Manifest, err)
	}

	// Find the entry's script.
	script := ""
	for path, out := range m.Outputs {
		if out.EntryPoint == cfg.Entry && strings.HasSuffix(path, ".js") {
			script = path
			break
		}
	}

	if script == "" {
		return nil, "", fmt.Errorf("page: Manifest %s has no script for Entry %q", cfg.Manifest, cfg.Entry)
	}

	// Walk the static imports for the chunks to preload and their CSS.
	var css, preloads []string
	seen := map[string]bool{script: true}
	queue := []string{script}
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]

		out := m.Outputs[path]
		if out.CSSBundle != "" && !seen[out.CSSBundle] {
			seen[out.CSSBundle] = true
			css = append(css, out.CSSBundle)
		}

		for _, imp := range out.Imports {
			if imp.Kind != "import-statement" || seen[imp.Path] {
				continue
			}

			if _, ok := m.Outputs[imp.Path]; !ok {
				continue
			}

			seen[imp.Path] = true
			preloads = append(preloads, imp.Path)
			queue = append(queue, imp.Path)
		}
	}

	// Write the tags: styles, preloads, then the entry script.
	base := strings.TrimSuffix(cfg.AssetsURL, "/")
	var pieces []piece
	tag := func(open, path, end string) {
		pieces = append(pieces, piece{text: []byte(open + assetURL(base, path) + `"`)}, piece{kind: pieceNonce}, piece{text: []byte(end)})
	}

	for _, p := range css {
		tag(`<link rel="stylesheet" href="`, p, ">\n")
	}

	for _, p := range preloads {
		tag(`<link rel="modulepreload" href="`, p, ">\n")
	}

	tag(`<script type="module" src="`, script, "></script>")

	// Hash the metafile for the version.
	sum := sha256.Sum256(data)

	return pieces, hex.EncodeToString(sum[:16]), nil
}

// assetURL returns the escaped URL of the built file at path, under base.
func assetURL(base, path string) string {
	path = strings.TrimPrefix(path, "./")
	u := (&url.URL{Path: "/" + path}).EscapedPath()

	return html.EscapeString(base + u)
}
