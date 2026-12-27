package apiserver

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestListParameters(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{
		"Garden/Plan.md":       []byte("x"),
		"Garden/deep/seeds.md": []byte("x"),
		"Garden2/plan.md":      []byte("x"),
		"caf\u00e9/a.md":       []byte("x"),
		"top.md":               []byte("x"),
	})
	list := func(params ...string) apiResponse {
		query := url.Values{}
		for i := 0; i < len(params); i += 2 {
			query.Add(params[i], params[i+1])
		}
		return h.request(http.MethodGet, "/api/list?"+query.Encode(), nil, testAPIToken)
	}
	for _, tc := range []struct {
		params []string
		want   string
	}{
		{nil, "Garden Garden/deep Garden2 caf\u00e9 Garden/Plan.md Garden/deep/seeds.md Garden2/plan.md caf\u00e9/a.md top.md"},
		{[]string{"path", "Garden"}, "Garden/deep Garden/Plan.md Garden/deep/seeds.md"},
		{[]string{"path", "Garden/"}, "Garden/deep Garden/Plan.md Garden/deep/seeds.md"},
		{[]string{"path", "cafe\u0301"}, "caf\u00e9/a.md"},
		{[]string{"path", "Garden", "regexp", "s"}, "Garden/deep/seeds.md"},
		{[]string{"regexp", "plan"}, "Garden2/plan.md"},
		{[]string{"regexp", "PLAN|TOP", "ignore_case", "true"}, "Garden/Plan.md Garden2/plan.md top.md"},
		{[]string{"regexp", "nothing"}, ""},
	} {
		resp := list(tc.params...)
		resp.require(t, http.StatusOK)
		var got struct{ Entries []EntryDTO }
		requireNoError(t, json.Unmarshal([]byte(resp.body), &got))
		var paths []string
		for _, entry := range got.Entries {
			paths = append(paths, entry.Path)
		}
		if strings.Join(paths, " ") != tc.want {
			t.Errorf("%q: %q, want %q", tc.params, paths, tc.want)
		}
	}
	for _, name := range []string{"q", "regex", "folder"} {
		list(name, "garden").require(t, http.StatusBadRequest, "unknown parameter", "regexp, ignore_case, path")
	}
	list("path", "garden").require(t, http.StatusNotFound, "Letter case")
	list("path", "top.md").require(t, http.StatusBadRequest, "is a file")
	list("path", "../x").require(t, http.StatusBadRequest)
	list("regexp", "a", "regexp", "b").require(t, http.StatusBadRequest, "more than once")
	list("regexp", "(").require(t, http.StatusBadRequest, "invalid regexp")
	list("ignore_case", "true").require(t, http.StatusBadRequest, "needs regexp")
	list("regexp", "a", "ignore_case", "maybe").require(t, http.StatusBadRequest)
}
