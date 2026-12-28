// Package web embeds the browser UI. It is plain ES modules with vendored
// libraries, so there is no build step.
package web

import "embed"

//go:embed all:static
var Static embed.FS
