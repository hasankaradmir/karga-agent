package envoy

import (
	"maps"
	"slices"
	"testing"
)

func TestParseListenerClusters(t *testing.T) {
	body := []byte(`{"configs":[
		{"name":"web","active_state":{"listener":{"filter_chains":[{"filters":[{"typed_config":{"route_config":{"virtual_hosts":[
			{"routes":[{"route":{"cluster":"a_web_p80"}},{"route":{"cluster":"a_api_p8080"}}]}]}}}]}]}}},
		{"name":"pg","active_state":{"listener":{"filter_chains":[{"filters":[{"typed_config":{"cluster":"db_pg_p5432"}}]}]}}},
		{"name":"warm","warming_state":{"listener":{"cluster":"not_yet"}}},
		{"name":"bad","error_state":{"details":"cannot bind 0.0.0.0:80"}}]}`)
	used, rejected, err := parseListenerClusters(body)
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(used)); !slices.Equal(got, []string{"a_api_p8080", "a_web_p80", "db_pg_p5432"}) {
		t.Errorf("clusters: %v", got)
	}
	if !slices.Equal(rejected, []string{"listener bad: cannot bind 0.0.0.0:80"}) {
		t.Errorf("rejected: %v", rejected)
	}
	if _, _, err := parseListenerClusters([]byte("{")); err == nil {
		t.Error("bad JSON: no error")
	}
}
