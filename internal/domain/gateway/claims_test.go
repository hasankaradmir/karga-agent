package gateway

import (
	"errors"
	"strings"
	"testing"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/fault"
)

func TestConflicts(t *testing.T) {
	web := Listener{Name: "web", Port: 443, Protocol: ProtocolHTTPS}
	pg := Listener{Name: "pg", Port: 5432, Protocol: ProtocolTCP}
	held := ClaimsOf([]Claim{
		{Release: "a", Service: "api", Listener: "web", Host: "a.example", Route: resource.Exposure{Host: "a.example", Path: "/"}.RouteKey(), TLSSecret: "cert"},
		{Release: "a", Service: "db", Listener: "pg"},
		{Release: "b", Service: "site", Listener: "web", Host: "b.example", Route: resource.Exposure{Host: "b.example", Path: "/"}.RouteKey(), TLSSecret: "bcert"},
	}, "b")
	for _, c := range []struct {
		name string
		l    Listener
		e    resource.Exposure
		want []string
	}{
		{"same host and path", web, resource.Exposure{Host: "a.example", Path: "/", TLS: &resource.ExposureTLS{Secret: "cert"}},
			[]string{"x: a.example/ is already routed to a/api: port already in use", "x: a already serves HTTPS for a.example with another certificate: port already in use"}},
		{"same tcp listener", pg, resource.Exposure{}, []string{"x: the listener is used by a/db: port already in use"}},
		{"another path", web, resource.Exposure{Host: "a.example", Path: "/other"},
			nil},
		{"the release's own route", web, resource.Exposure{Host: "b.example", Path: "/", TLS: &resource.ExposureTLS{Secret: "other"}}, nil},
	} {
		var got []string
		for _, err := range held.Conflicts("x", c.l, c.e, "b") {
			if !errors.Is(err, fault.ErrPortInUse) {
				t.Errorf("%s: %v is not ErrPortInUse", c.name, err)
			}
			got = append(got, err.Error())
		}
		if strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
	if !held.InUse("web") || !held.InUse("pg") || held.InUse("other") {
		t.Error("InUse")
	}
}

func TestProtocolError(t *testing.T) {
	tls := &resource.ExposureTLS{Secret: "s"}
	for _, c := range []struct {
		l    Listener
		e    resource.Exposure
		want string
	}{
		{Listener{Name: "pg", Protocol: ProtocolTCP}, resource.Exposure{Host: "a"}, "x: pg is a tcp listener and takes no host, path or tls"},
		{Listener{Name: "web", Protocol: ProtocolHTTP}, resource.Exposure{}, "x: web is an http listener and needs a host"},
		{Listener{Name: "s", Protocol: ProtocolHTTPS}, resource.Exposure{Host: "a"}, "x: s is an https listener and needs tls.secret"},
		{Listener{Name: "web", Protocol: ProtocolHTTP}, resource.Exposure{Host: "a", TLS: tls}, "x: web is a plain http listener; use an https listener for tls"},
		{Listener{Name: "s", Protocol: ProtocolHTTPS}, resource.Exposure{Host: "a", TLS: tls}, ""},
		{Listener{Name: "pg", Protocol: ProtocolTCP}, resource.Exposure{}, ""},
	} {
		err := ProtocolError("x", c.l, c.e)
		if got := ""; err != nil {
			got = err.Error()
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		} else if c.want != "" {
			t.Errorf("no error, want %q", c.want)
		}
	}
}
