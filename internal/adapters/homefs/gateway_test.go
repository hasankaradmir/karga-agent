package homefs

import (
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hasankaradmir/karga-agent/internal/domain/gateway"
	"github.com/hasankaradmir/karga-agent/internal/ports"
)

func TestDocumentsAndRevisions(t *testing.T) {
	s, err := gateway.ParseDocument([]byte("apiVersion: karga.io/v1alpha1\nkind: Gateway\n"))
	if err != nil || !slices.Equal(s.Listen, []string{gateway.DefaultListen}) || !slices.Equal(s.Listeners, gateway.DefaultListeners()) {
		t.Fatalf("defaults: %+v %v", s, err)
	}
	for doc, want := range map[string]string{
		"kind: Gateway\n": `apiVersion ""`,
		"apiVersion: karga.io/v1alpha1\nkind: Gateway\nspec:\n  listenrs: []\n": "field listenrs not found",
		"apiVersion: karga.io/v1alpha1\nkind: Gateway\nextra: 1\n":              "field extra not found",
	} {
		if _, err := gateway.ParseDocument([]byte(doc)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", doc, err)
		}
	}
	in := gateway.Settings{Listen: []string{"0.0.0.0"}, AccessLog: true, Listeners: []gateway.Listener{{Name: "pg", Port: 5432, Protocol: gateway.ProtocolTCP,
		ListenerOptions: gateway.ListenerOptions{ProxyProtocol: "v2"}}}}
	if out, err := gateway.ParseDocument(gateway.Document(in)); err != nil || !reflect.DeepEqual(out, in) {
		t.Fatalf("round trip: %+v %v\n%s", out, err, gateway.Document(in))
	}
	if out, _ := gateway.ParseDocument(gateway.Document(gateway.Settings{Listen: []string{"127.0.0.1"}})); out.Listeners == nil || len(out.Listeners) != 0 {
		t.Fatalf("no listeners is a choice, not the defaults: %+v", out)
	}

	home := t.TempDir()
	for i := range 12 {
		in.Listeners[0].Port = 5000 + i
		if n, err := (Gateway{Home: home}).WriteRevision(in, "alice", "apply"); err != nil || n != i+1 {
			t.Fatalf("revision %d: %d %v", i+1, n, err)
		}
	}
	revs, _ := (Gateway{Home: home}).Revisions()
	if len(revs) != gateway.KeepRevisions || revs[0].Revision != 3 || revs[9].Revision != 12 {
		t.Fatalf("kept: %+v", revs)
	}
	if _, err := os.Stat((Gateway{Home: home}).revisionPath(2)); !os.IsNotExist(err) {
		t.Fatalf("revision 2 not pruned: %v", err)
	}
	if err := (Gateway{Home: home}).DropRevision(12); err != nil {
		t.Fatal(err)
	}
	if s, n, err := (Gateway{Home: home}).Settings(0); err != nil || n != 11 || s.Listeners[0].Port != 5010 {
		t.Fatalf("in force after the drop: %d %+v %v", n, s, err)
	}
	if _, _, err := (Gateway{Home: home}).Settings(2); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("a pruned revision: %v", err)
	}
	if n, err := (Gateway{Home: home}).WriteRevision(in, "", "x"); err != nil || n != 12 {
		t.Fatalf("after a drop the number is reused: %d %v", n, err)
	}
}
