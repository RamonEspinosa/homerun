// Package app defines the product's name, once. The command, service, folders,
// environment variables and names on GitHub are all derived from it.
package app

import (
	"reflect"
	"strconv"
	"strings"
	"time"
)

// Name is the command. ./install reads it from this line.
const Name = "homerun"

// Set by ./install and release/publish.sh.
var (
	Version   = "development"
	SourceDir = "" // empty in a published program
	// Built is "release" for a published program and "main" for one built from
	// published source. Anything else is somebody's own work, which automatic
	// updates leave alone.
	Built = ""
	// CommitTime is when the source was committed, in Unix seconds.
	CommitTime = ""
	// Repo is where this project's releases are, as owner/repo.
	Repo = ""
)

// Committed is CommitTime, or the zero time if not known.
func Committed() time.Time {
	if n, err := strconv.ParseInt(CommitTime, 10, 64); err == nil && n > 0 {
		return time.Unix(n, 0)
	}
	return time.Time{}
}

// Project is Repo, or else the repo that the source's import path names.
func Project() string {
	if Repo != "" {
		return Repo
	}
	type here struct{}
	path := strings.TrimPrefix(reflect.TypeFor[here]().PkgPath(), "github.com/")
	return strings.TrimSuffix(path, "/internal/app")
}

// Env names an environment variable of this program, such as HOMERUN_CONFIG_DIR.
func Env(suffix string) string { return strings.ToUpper(Name) + "_" + suffix }
