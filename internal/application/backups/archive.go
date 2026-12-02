// The volume backup format and reading and writing it.

package backups

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/hasankaradmir/karga-agent/internal/domain/mounts"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

// A volume backup is a gzipped tar: a manifest entry, then the volume's files below "data/".
const (
	backupManifest = "karga-backup.yaml"
	backupRoot     = "data"
)

// Manifest describes a volume backup file.
type Manifest struct {
	Release   string    `yaml:"release"`
	Volume    string    `yaml:"volume"`
	MountPath string    `yaml:"mountPath"`
	Created   time.Time `yaml:"created"`
}

// Write copies volume of release rel, through the workload src that mounts it on rt, to w as a
// backup archive made at now.
func Write(ctx context.Context, rt ports.Runtime, now func() time.Time, rel, volume string, src mounts.Mounter, w io.Writer) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	man, _ := yaml.Marshal(Manifest{Release: rel, Volume: volume, MountPath: src.Path, Created: now().UTC()})
	if err := tw.WriteHeader(&tar.Header{Name: backupManifest, Mode: 0o600, Size: int64(len(man)), ModTime: now()}); err != nil {
		return err
	}
	if _, err := tw.Write(man); err != nil {
		return err
	}
	pr, pw := io.Pipe()
	exported := make(chan struct{})
	go func() { defer close(exported); pw.CloseWithError(rt.ExportPath(ctx, src.Runtime, src.Path, pw)) }()
	// The export ends before this returns: closing the reader makes a write it is blocked on fail.
	defer func() { _ = pr.Close(); <-exported }()
	if err := retar(tar.NewReader(pr), tw, path.Base(src.Path), backupRoot); err != nil {
		_ = pr.CloseWithError(err)
		return fmt.Errorf("copy volume %s: %w", volume, err)
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// Open reads a backup's manifest and returns the reader of the files after it; name names the
// backup in errors.
func Open(r io.Reader, name string) (Manifest, *tar.Reader, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("%s is not a karga volume backup: %w: %w", name, ports.ErrInvalid, err)
	}
	tr := tar.NewReader(gz)
	h, err := tr.Next()
	if err != nil || h.Name != backupManifest {
		return Manifest{}, nil, fmt.Errorf("%s is not a karga volume backup: %w", name, ports.ErrInvalid)
	}
	var man Manifest
	if err := yaml.NewDecoder(tr).Decode(&man); err != nil {
		return Manifest{}, nil, fmt.Errorf("%s: manifest: %w: %w", name, ports.ErrInvalid, err)
	}
	return man, tr, nil
}

// retar copies tar entries below from/ to below to/ (the entry from itself becomes to).
func retar(tr *tar.Reader, tw *tar.Writer, from, to string) error {
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if !moveEntry(h, from, to) {
			continue
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
}

// moveEntry renames entry h, and a hard link's target, from below from/ to below to/; false leaves
// it out (it, or what it links to, is not below from/).
func moveEntry(h *tar.Header, from, to string) bool {
	name, ok := moved(h.Name, from, to)
	if !ok {
		return false
	}
	h.Name = name
	if h.Typeflag == tar.TypeLink {
		if h.Linkname, ok = moved(h.Linkname, from, to); !ok {
			return false
		}
	}
	return true
}

// moved is name below from/ as below to/ (from itself becomes to/); false when it is not below from.
func moved(name, from, to string) (string, bool) {
	name = strings.TrimPrefix(name, "./")
	if name == from || name == from+"/" {
		return to + "/", true
	}
	rest, ok := strings.CutPrefix(name, from+"/")
	return to + "/" + rest, ok
}

// Extract copies the volume's files of a backup, read from tr after Open, to tw, relative to the
// volume's root.
func Extract(tr *tar.Reader, tw *tar.Writer) error { return retar(tr, tw, backupRoot, ".") }
