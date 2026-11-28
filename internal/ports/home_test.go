package ports

import "testing"

func TestHomeLabels(t *testing.T) {
	managed := map[string]string{LabelManaged: "true"}
	if got := WithHome("/h", managed); got[LabelHome] != "/h" || managed[LabelHome] != "" {
		t.Fatalf("WithHome: %v (input %v)", got, managed)
	}
	if got := WithHome("", managed); got[LabelHome] != "" {
		t.Fatalf("no home: %v", got)
	}
	if got := WithHome("/h", map[string]string{"x": "y"}); got[LabelHome] != "" {
		t.Fatalf("not karga's: %v", got)
	}
	if got := WithHome("/h", map[string]string{LabelManaged: "true", LabelHome: "/other"}); got[LabelHome] != "/other" {
		t.Fatalf("set already: %v", got)
	}
	for _, tc := range []struct {
		home, label string
		want        bool
	}{{"/h", "/h", true}, {"/h", "", true}, {"/h", "/other", false}, {"", "/other", true}} {
		if got := OfHome(tc.home, map[string]string{LabelHome: tc.label}); got != tc.want {
			t.Errorf("OfHome(%q, %q) = %v", tc.home, tc.label, got)
		}
	}
}
