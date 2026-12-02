package backups

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"slices"
	"testing"
)

// retar moves the entries below from/ to below to/, links with them; others are left out.
func TestRetar(t *testing.T) {
	var in bytes.Buffer
	tw := tar.NewWriter(&in)
	for _, h := range []tar.Header{
		{Name: "./data/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "data/a", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
		{Name: "data/sub/b", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
		{Name: "data/l", Typeflag: tar.TypeLink, Linkname: "data/a"},
		{Name: "data/out", Typeflag: tar.TypeLink, Linkname: "other/x"},
		{Name: "other/c", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
		{Name: "database", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
	} {
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			_, _ = tw.Write([]byte("x"))
		}
	}
	_ = tw.Close()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	if err := retar(tar.NewReader(&in), w, "data", "."); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	var got []string
	r := tar.NewReader(&out)
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, h.Name+">"+h.Linkname)
	}
	want := []string{"./>", "./a>", "./sub/b>", "./l>./a"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}
