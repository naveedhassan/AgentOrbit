// Package factories embeds the built-in Open Factory Spec factories. Each
// top-level directory is one factory; the orchestrator seeds them into the
// database as read-only built-ins at startup.
package factories

import (
	"embed"
	"io/fs"
)

//go:embed *
var embedded embed.FS

// FS is the tree of built-in factories, one directory per factory (plus
// this file, which seeding skips because it is not a directory).
var FS fs.FS = embedded

// Default is the factory a workstream uses when none is chosen, and the one
// workstreams created before factories existed are pinned to.
const Default = "feature-work"
