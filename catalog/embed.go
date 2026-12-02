// Package catalog holds the apps that can be installed, one manifest per
// directory: <app>/manifest.yaml. It stays empty until the apps are curated
// (E-206); the tests install the reference apps in test/apps instead.
package catalog

import "embed"

// FS embeds the whole folder: an empty catalog still has this file.
//
//go:embed *
var FS embed.FS
