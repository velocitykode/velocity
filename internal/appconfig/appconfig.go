// Package appconfig lets a framework package read its settings from the
// app's config struct by field prefix, the way velocity.New reads the core
// services' settings. Package velocity sets Read and Err in init; queue,
// mail, auth/apikey, sse, websocket, ai and oauth call them.
package appconfig

// Read sets each exported field of dst, a pointer to the package's
// DefaultConfig, from app's field prefix plus the field name, and returns
// each app field it refuses: promoted or of another type. app is a
// *velocity.App; a nil or zero one reads nothing.
var Read func(app any, prefix string, dst any) error

// Err names each setting error in err by its app field and key, such as DBURL
// and DB_URL for URL of db. Other errors, and any error of a nil or zero app,
// stay as they are.
var Err func(app any, err error) error
