// Package assets holds the application artwork.
package assets

import "embed"

//go:embed AppIcon.icon/Assets/Light.png
var Icon []byte

//go:embed AppIcon.icon/Assets/Dark.png
var DarkIcon []byte

//go:embed icons/*.svg
var Icons embed.FS
