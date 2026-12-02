package gateway

import (
	"testing"
	"time"
)

// Limits parses a listener's options and refuses, in a fixed order, what does not parse and what
// its protocol does not take.
func TestLimits(t *testing.T) {
	http := func(o ListenerOptions) Listener {
		return Listener{Name: "web", Port: 80, Protocol: ProtocolHTTP, ListenerOptions: o}
	}
	tcp := func(o ListenerOptions) Listener {
		return Listener{Name: "pg", Port: 5432, Protocol: ProtocolTCP, ListenerOptions: o}
	}
	for _, c := range []struct {
		l    Listener
		want Limits
		err  string
	}{
		{http(ListenerOptions{Timeout: "30s", IdleTimeout: "5m", MaxBody: "1Mi", RateLimit: "100/s"}),
			Limits{Timeout: 30 * time.Second, IdleTimeout: 5 * time.Minute, MaxBodyBytes: 1 << 20, RateRequests: 100, RatePer: time.Second}, ""},
		{http(ListenerOptions{RateLimit: "20/m"}), Limits{RateRequests: 20, RatePer: time.Minute}, ""},
		{tcp(ListenerOptions{IdleTimeout: "1h", ProxyProtocol: "v2"}), Limits{IdleTimeout: time.Hour}, ""},
		{http(ListenerOptions{Timeout: "soon", IdleTimeout: "-1s"}), Limits{IdleTimeout: -time.Second},
			"timeout: \"soon\" is not a duration such as 30s\nidleTimeout: \"-1s\" is not a duration such as 30s"},
		{http(ListenerOptions{MaxBody: "lots"}), Limits{}, "maxBody: "},
		{http(ListenerOptions{MaxBody: "17Mi"}), Limits{}, "maxBody: 17Mi must be between 1 and 16Mi"},
		{http(ListenerOptions{RateLimit: "0/s"}), Limits{RatePer: time.Second}, "rateLimit: \"0/s\" must be requests per second or minute, such as 100/s"},
		{http(ListenerOptions{RateLimit: "5/h"}), Limits{RateRequests: 5}, "rateLimit: \"5/h\" must be requests per second or minute, such as 100/s"},
		{tcp(ListenerOptions{ProxyProtocol: "v3"}), Limits{}, "proxyProtocol: \"v3\" must be v1 or v2"},
		{tcp(ListenerOptions{Timeout: "1s", MaxBody: "1Ki", RateLimit: "1/s", RedirectHTTPS: true}),
			Limits{Timeout: time.Second, MaxBodyBytes: 1024, RateRequests: 1, RatePer: time.Second}, "maxBody, rateLimit, redirectHTTPS, timeout cannot be set on a tcp listener"},
		{http(ListenerOptions{ProxyProtocol: "v1"}), Limits{}, "proxyProtocol cannot be set on a http listener"},
		{Listener{Name: "s", Port: 443, Protocol: ProtocolHTTPS, ListenerOptions: ListenerOptions{RedirectHTTPS: true}}, Limits{}, "redirectHTTPS cannot be set on a https listener"},
		{http(ListenerOptions{Timeout: "x", MaxBody: "17Mi", RateLimit: "x", ProxyProtocol: "v9"}), Limits{},
			"timeout: \"x\" is not a duration such as 30s\nmaxBody: 17Mi must be between 1 and 16Mi\nrateLimit: \"x\" must be requests per second or minute, such as 100/s\n" +
				"proxyProtocol: \"v9\" must be v1 or v2\nproxyProtocol cannot be set on a http listener"},
	} {
		got, err := c.l.Limits()
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if c.err == "maxBody: " {
			if len(msg) < len(c.err) || msg[:len(c.err)] != c.err {
				t.Errorf("%+v: %q", c.l.ListenerOptions, msg)
			}
			continue
		}
		if msg != c.err || got != c.want {
			t.Errorf("%+v:\n got %+v %q\nwant %+v %q", c.l.ListenerOptions, got, msg, c.want, c.err)
		}
	}
}
