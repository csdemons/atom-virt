// Package web holds the UI assets compiled into the binary.
package web

import "embed"

// Assets contains the single-page UI. Everything is embedded so atom-virt ships
// as one static binary with no asset directory to lose.
//
//go:embed index.html app.js console.js style.css
var Assets embed.FS
