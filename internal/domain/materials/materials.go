// Package materials holds which files a release's resources give its containers to mount: a
// Config's files and a Secret's values, each resource in a directory of its own.
package materials

import (
	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
)

// The directories the files of each kind go to, below a revision's directory.
const (
	Configs = "configs"
	Secrets = "secrets"
)

// Subs are every kind's directory: what is no longer in a manifest is removed from each.
var Subs = []string{Configs, Secrets}

// Dir is the files of one resource, in directory Name below Sub.
type Dir struct {
	Key   planning.Key
	Sub   string
	Name  string
	Files map[string]string
}

// DirsOf are the directories rs's Configs and Secrets give, in rs's order; other kinds give none.
func DirsOf(rs []resource.Resource) []Dir {
	var dirs []Dir
	for _, r := range rs {
		switch s := r.Spec.(type) {
		case *resource.ConfigSpec:
			dirs = append(dirs, Dir{Key: planning.KeyOf(r), Sub: Configs, Name: r.Metadata.Name, Files: s.Files})
		case *resource.SecretSpec:
			dirs = append(dirs, Dir{Key: planning.KeyOf(r), Sub: Secrets, Name: r.Metadata.Name, Files: s.Values})
		}
	}
	return dirs
}
