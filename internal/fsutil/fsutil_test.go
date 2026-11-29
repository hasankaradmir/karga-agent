package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.yaml")
	for _, content := range []string{"one", "two"} {
		if err := WriteFile(p, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(p)
		if err != nil || string(got) != content {
			t.Fatalf("content %q %v", got, err)
		}
	}
	if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("mode: %v %v", info.Mode(), err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
	if err := WriteFile(filepath.Join(dir, "missing", "b"), nil, 0o600); err == nil {
		t.Fatal("a missing directory was not reported")
	}
}

func TestMkdirAll(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "a", "b", "c")
	if err := MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("created %v %v", fi, err)
	}
	if err := MkdirAll(p, 0o700); err != nil { // there already
		t.Fatal(err)
	}
	file := filepath.Join(root, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MkdirAll(filepath.Join(file, "x"), 0o700); err == nil {
		t.Fatal("a directory below a file")
	}
}

func TestRemoveTemporary(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "gateway", "proxy")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	left, err := os.CreateTemp(sub, ".envoy.yaml.tmp-*") // as WriteFile names them
	if err != nil {
		t.Fatal(err)
	}
	_ = left.Close()
	keep := []string{"envoy.yaml", ".hidden", "x.tmp-1", ".a.tmp-", ".a.tmp-1x", ".tmp-1"}
	for _, n := range keep {
		if err := os.WriteFile(filepath.Join(sub, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveTemporary(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(left.Name()); !os.IsNotExist(err) {
		t.Fatalf("%s left: %v", left.Name(), err)
	}
	for _, n := range keep {
		if _, err := os.Stat(filepath.Join(sub, n)); err != nil {
			t.Fatalf("%s removed: %v", n, err)
		}
	}
}
