// Package web embeds the static assets (CSS, JS, images) into the binary.
package web

import "embed"

// Static holds everything under web/static.
//
//go:embed static
var Static embed.FS
