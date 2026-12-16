// Package appinfo provides the version of the running build from its manifest.
package appinfo

import (
	_ "embed"
	"encoding/xml"
	"strings"
)

//go:embed info.xml
var manifest []byte

var version = manifestVersion()

func manifestVersion() string {
	var info struct {
		Version string `xml:"version"`
	}
	if err := xml.Unmarshal(manifest, &info); err != nil || strings.TrimSpace(info.Version) == "" {
		panic("invalid embedded appinfo/info.xml version")
	}
	return strings.TrimSpace(info.Version)
}

// Version is the compiled image version, independent of AppAPI's APP_VERSION
// deployment value (which can lag an image replacement in manual installs).
func Version() string { return version }
