// Package catalog holds the apps that can be installed, one manifest per
// directory: <app>/manifest.yaml, each curated and tested once (E-206,
// E-356). The annotations cell.internal/description and category are what
// the console's catalog shows; the tests install the reference apps in
// test/apps instead.
package catalog

import "embed"

// FS embeds the whole folder: an empty catalog still has this file.
//
//go:embed *
var FS embed.FS
