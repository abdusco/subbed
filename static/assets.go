package static

import "embed"

// Libraries contains vendored browser libraries shared by the player and studio.
//
//go:embed *.min.js
var Libraries embed.FS
