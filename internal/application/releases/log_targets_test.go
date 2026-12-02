package releases

import (
	"slices"
	"testing"

	"github.com/hasankaradmir/karga-sdk/resource"

	"github.com/hasankaradmir/karga-agent/internal/domain/planning"
	"github.com/hasankaradmir/karga-agent/internal/domain/release"
)

func TestSelectLogTargets(t *testing.T) {
	applied := []release.AppliedResource{
		{Kind: resource.KindWorkload, Name: "web", RuntimeName: "app-web-1"},
		{Kind: resource.KindVolume, Name: "data", RuntimeName: "app-data"},
		{Kind: resource.KindWorkload, Name: "db", RuntimeName: "app-db-1"},
		{Kind: planning.KindProxy, Name: planning.ProxyResource, RuntimeName: "app-karga-proxy-1"},
	}
	for _, c := range []struct {
		req     LogsRequest
		applied []release.AppliedResource
		want    []logTarget
		err     string
	}{
		{LogsRequest{Release: "app"}, applied, []logTarget{{"db", "app-db-1"}, {"web", "app-web-1"}}, ""},
		{LogsRequest{Release: "app", Workloads: []string{"web", "db"}}, applied, []logTarget{{"web", "app-web-1"}, {"db", "app-db-1"}}, ""},
		{LogsRequest{Release: "app", Proxy: true}, applied, []logTarget{{"proxy", "app-karga-proxy-1"}}, ""},
		{LogsRequest{Release: "app", Workloads: []string{"nope"}}, applied, nil, `release app has no workload "nope" (workloads: db, web)`},
		{LogsRequest{Release: "app", Proxy: true}, applied[:3], nil, "release app has no proxy"},
		{LogsRequest{Release: "app"}, applied[1:2], nil, "release app has no workloads"},
	} {
		got, err := selectLogTargets(c.req, c.applied)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if msg != c.err || !slices.Equal(got, c.want) {
			t.Errorf("%+v: %v %q", c.req, got, msg)
		}
	}
}
