package main

import "runtime/debug"

// version is set at build time with -ldflags "-X main.version=<v>" (make
// build does it); empty falls back to the build info: see resolveVersion.
var version string

const (
	// develVersion is the main module version Go records for a build without
	// a usable VCS version (go build -buildvcs=false, go run): it names no
	// release.
	develVersion = "(devel)"
	// settingRevision and settingModified are the build settings Go records
	// from the checkout: the commit hash, and whether files had changed.
	settingRevision = "vcs.revision"
	settingModified = "vcs.modified"
	// modifiedTrue is settingModified's value for a checkout with uncommitted
	// changes.
	modifiedTrue = "true"
	// shortRevisionLength keeps a commit hash unique in practice and short in
	// logs, as Go pseudo-versions do.
	shortRevisionLength = 12
	// dirtySuffix marks a build from a checkout with uncommitted changes, as
	// git describe --dirty does.
	dirtySuffix = "-dirty"
	// devVersion names a build that carries no version information at all.
	devVersion = "dev"
)

// appVersion returns this binary's version: the version command prints it,
// and the MCP server advertises it.
func appVersion() string {
	return resolveVersion(version, debug.ReadBuildInfo)
}

// resolveVersion returns stamped when set; else the main module version
// unless it is (devel); else the commit hash, cut to shortRevisionLength,
// with dirtySuffix for a modified checkout; else devVersion.
func resolveVersion(stamped string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	if stamped != "" {
		return stamped
	}

	info, ok := readBuildInfo()
	if !ok || info == nil {
		return devVersion
	}

	if v := info.Main.Version; v != "" && v != develVersion {
		return v
	}

	var (
		revision string
		modified bool
	)

	for _, s := range info.Settings {
		switch s.Key {
		case settingRevision:
			revision = s.Value
		case settingModified:
			modified = s.Value == modifiedTrue
		}
	}

	if revision == "" {
		return devVersion
	}

	if len(revision) > shortRevisionLength {
		revision = revision[:shortRevisionLength]
	}

	if modified {
		revision += dirtySuffix
	}

	return revision
}
