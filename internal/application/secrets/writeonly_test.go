package secrets

import (
	"reflect"
	"strings"
	"testing"

	"github.com/hasankaradmir/karga-sdk/packages"
)

func TestMaskDropHasValues(t *testing.T) {
	m := map[string]any{"database": map[string]any{"password": "hunter2", "user": "app"}, "token": nil}
	paths := [][]string{{"database", "password"}, {"token"}, {"missing", "x"}}
	masked := packages.MaskValues(m, paths)
	want := map[string]any{"database": map[string]any{"password": "<redacted>", "user": "app"}, "token": nil}
	if !reflect.DeepEqual(masked, want) {
		t.Fatalf("mask: %#v", masked)
	}
	if m["database"].(map[string]any)["password"] != "hunter2" {
		t.Fatal("Mask modified its input")
	}
	if rp := MaskedPaths(masked); len(rp) != 1 || strings.Join(rp[0], ".") != "database.password" {
		t.Fatalf("redacted paths: %v", rp)
	}
	dropped := DropValues(masked, MaskedPaths(masked))
	if HasValue(dropped, []string{"database", "password"}) || !HasValue(dropped, []string{"database", "user"}) || HasValue(m, []string{"token"}) {
		t.Fatalf("drop/has: %#v", dropped)
	}
}
