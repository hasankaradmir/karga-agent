// Package homefs keeps karga-server's files under KARGA_HOME besides the state: the state key, the
// releases' Config and Secret files and proxy directories, the gateway's files and the volumes'
// restore points. It implements the file ports (ports.KeyStore, ports.ReleaseFiles, ...); writes are
// atomic (internal/fsutil) and directories private to the karga user unless a container mounts them.
package homefs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-server/internal/domain/planning"
	"github.com/hasankaradmir/karga-server/internal/fsutil"
	homedir "github.com/hasankaradmir/karga-server/internal/home"
	"github.com/hasankaradmir/karga-server/internal/ports"
)

// File modes for materialized Config and Secret files. The revision directory is private to the
// karga user; the mounted directory and files are world-readable so any uid inside the container
// can read them (bind mounts keep host ownership).
const (
	privateDirMode = 0o700
	mountDirMode   = 0o755
	mountFileMode  = 0o644
)

// Releases are the releases' files under a KARGA_HOME (ports.ReleaseFiles).
type Releases struct{ Home string }

var _ ports.ReleaseFiles = Releases{}

func (f Releases) layout() homedir.Layout { return homedir.Layout(f.Home) }

// Materialize writes Config and Secret resources to host directories and returns the directory per
// resource for bind mounting.
//
// The directories are updated in place, never removed and recreated: running containers bind mount
// them, and a container keeps the directory it mounted, so a recreated one would leave them with an
// empty, deleted directory. Changed files are replaced atomically; files and resources the manifest
// no longer has are removed.
func (f Releases) Materialize(rel string, revision int, rs []resource.Resource) (map[planning.Key]string, error) {
	base := f.layout().Revision(rel, revision)
	for _, d := range []string{f.layout().Releases(), filepath.Dir(base), base} {
		if err := mkdirMode(d, privateDirMode); err != nil {
			return nil, err
		}
	}

	paths := map[planning.Key]string{}
	keep := map[string]map[string]bool{"configs": {}, "secrets": {}}
	for _, r := range rs {
		var sub string
		var files map[string]string
		switch s := r.Spec.(type) {
		case *resource.ConfigSpec:
			sub, files = "configs", s.Files
		case *resource.SecretSpec:
			sub, files = "secrets", s.Values
		default:
			continue
		}
		if err := mkdirMode(filepath.Join(base, sub), privateDirMode); err != nil {
			return nil, err
		}
		dir := filepath.Join(base, sub, r.Metadata.Name)
		if err := mkdirMode(dir, mountDirMode); err != nil {
			return nil, err
		}
		if err := syncDir(dir, files); err != nil {
			return nil, fmt.Errorf("write %s %s: %w", r.Kind, r.Metadata.Name, err)
		}
		keep[sub][r.Metadata.Name] = true
		paths[planning.KeyOf(r)] = dir
	}
	for sub, names := range keep {
		if err := removeOthers(filepath.Join(base, sub), names); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

// syncDir makes dir hold exactly files: unchanged files are left alone, changed ones are replaced
// atomically (written next to them, then renamed over them) and others are removed.
func syncDir(dir string, files map[string]string) error {
	for name, content := range files {
		p := filepath.Join(dir, name)
		if old, err := os.ReadFile(p); err == nil && string(old) == content {
			if err := os.Chmod(p, mountFileMode); err != nil {
				return err
			}
			continue
		}
		if err := fsutil.WriteFile(p, []byte(content), mountFileMode); err != nil {
			return err
		}
	}
	keep := map[string]bool{}
	for name := range files {
		keep[name] = true
	}
	return removeOthers(dir, keep)
}

// removeOthers removes the entries of dir that keep does not name; a missing dir has none.
func removeOthers(dir string, keep map[string]bool) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !keep[e.Name()] {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// mkdirMode creates dir if needed and sets its mode regardless of umask.
func mkdirMode(dir string, mode os.FileMode) error {
	if err := os.Mkdir(dir, mode); err != nil && !os.IsExist(err) {
		return err
	}
	return os.Chmod(dir, mode)
}

// ReadMounted reads file name of a directory Materialize returned.
func (Releases) ReadMounted(dir, name string) ([]byte, error) {
	return os.ReadFile(filepath.Join(dir, name))
}

// SecretValue reads key of Secret secret of revision of rel.
func (f Releases) SecretValue(rel string, revision int, secret, key string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(f.layout().Revision(rel, revision), "secrets", secret, key))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %w", ports.ErrNotFound, err)
	}
	return b, err
}

// SecretValues are the Secret values every revision of rel kept; a file it cannot read is skipped
// and reported in the error.
func (f Releases) SecretValues(rel string) ([][]byte, error) {
	files, _ := filepath.Glob(filepath.Join(f.layout().Release(rel), "*", "secrets", "*", "*"))
	var out [][]byte
	var errs []error
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, b)
	}
	return out, errors.Join(errs...)
}

// RemoveRevision removes the files of revision of rel.
func (f Releases) RemoveRevision(rel string, revision int) error {
	return os.RemoveAll(f.layout().Revision(rel, revision))
}

// RemoveRelease removes the files of every revision of rel.
func (f Releases) RemoveRelease(rel string) error { return os.RemoveAll(f.layout().Release(rel)) }

// ProxyDir holds rel's release proxy configuration and admin sockets.
func (f Releases) ProxyDir(rel string) string { return f.layout().Proxies(rel) }

// RemoveProxyConfig removes rel's proxy listeners, clusters and exposures.
func (f Releases) RemoveProxyConfig(rel string) error {
	for _, name := range []string{"lds.yaml", "cds.yaml", "expose.yaml"} {
		if err := os.Remove(filepath.Join(f.ProxyDir(rel), name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// RemoveProxyInstance removes the directory of one of rel's proxy instances.
func (f Releases) RemoveProxyInstance(rel, instance string) error {
	return os.RemoveAll(filepath.Join(f.ProxyDir(rel), instance))
}

// RemoveProxyDir removes all of rel's proxy files.
func (f Releases) RemoveProxyDir(rel string) error { return os.RemoveAll(f.ProxyDir(rel)) }

// Files are the file ports of the KARGA_HOME home.
func Files(home string) ports.Files {
	return ports.Files{Keys: Keys{Home: home}, Releases: Releases{Home: home}, Gateway: Gateway{Home: home}, GatewaySettings: Gateway{Home: home}, Volumes: Volumes{Home: home}}
}
