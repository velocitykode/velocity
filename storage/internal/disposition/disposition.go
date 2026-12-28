// Package disposition holds the one rule for how a stored file opens in a
// browser, so storage and its s3 driver send the same headers.
package disposition

import (
	"cmp"
	"mime"
	"path"
	"strings"
)

// inline are the image types a browser shows without running code.
var inline = map[string]bool{
	"image/png":    true,
	"image/jpeg":   true,
	"image/gif":    true,
	"image/webp":   true,
	"image/avif":   true,
	"image/bmp":    true,
	"image/x-icon": true,
}

// Type returns typ in its normal form, such as text/html; charset=utf-8, or
// application/octet-stream when typ is empty, does not parse, or is a list.
func Type(typ string) string {
	media, params, err := mime.ParseMediaType(typ)
	if err != nil || strings.Contains(typ, ",") {
		return "application/octet-stream"
	}

	return cmp.Or(mime.FormatMediaType(media, params), "application/octet-stream")
}

// Of returns the Content-Disposition for the file under key of content type
// typ: inline for a raster image type, attachment for every other type.
func Of(key, typ string) string {
	// Name the download after the last segment of the key.
	name := path.Base(key)
	media, _, _ := strings.Cut(Type(typ), ";")
	if inline[media] {
		return `inline; filename="` + name + `"`
	}

	return `attachment; filename="` + name + `"`
}
