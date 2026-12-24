package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"github.com/warriorguo/ozx_apm/server/internal/clientconfig"
)

func TestClientConfigHandler(t *testing.T) {
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"environments":{"staging":{"history":[
			{"version":1,"at":"2026-12-24T15:11:27Z","config":{"version":1}},
			{"version":2,"at":"2026-12-24T15:12:10Z","config":{"version":2,"features":[{"id":"coop","enabled":false}],
			 "experiments":[{"id":"x","arms":[{"id":"a"},{"id":"b","features":[{"id":"coop","enabled":true}]}]}]}},
			{"version":3,"config":"broken"}]},
			"prod":{"history":[{"version":1,"config":{"version":1}}]}}}`))
	}))
	defer release.Close()
	h := NewClientConfigHandler(clientconfig.NewSource(release.URL), zap.NewNop())
	get := func(h *ClientConfigHandler, query string) (int, clientConfigResponse) {
		w := httptest.NewRecorder()
		h.Get(w, httptest.NewRequest(http.MethodGet, "/api/client-config?"+query, nil))
		var resp clientConfigResponse
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return w.Code, resp
	}

	code, resp := get(h, "version=2&app_version=1.0&arm=x:b")
	if code != 200 || resp.Status != "ok" || resp.Env != "staging" || resp.EnvReported || resp.PublishedAt == "" || len(resp.Config) == 0 {
		t.Fatalf("%d %+v", code, resp)
	}
	if f := resp.Effective.Features; len(f) != 1 || !f[0].Enabled || f[0].Source != "x:b" {
		t.Errorf("features %+v", f)
	}
	if _, resp = get(h, "version=1&env=prod"); resp.Status != "ok" || !resp.EnvReported || resp.Env != "prod" {
		t.Errorf("%+v", resp)
	}
	if _, resp = get(h, "version=1"); resp.Status != "ambiguous" || len(resp.Envs) != 2 || resp.Effective != nil {
		t.Errorf("%+v", resp)
	}
	if _, resp = get(h, "version=2&env=prod"); resp.Status != "not_found" {
		t.Errorf("%+v", resp)
	}
	if _, resp = get(NewClientConfigHandler(nil, zap.NewNop()), "version=1"); resp.Status != "not_configured" {
		t.Errorf("%+v", resp)
	}
	for query, want := range map[string]int{"": 400, "version=0": 400, "version=x": 400, "version=2&arm=x": 400, "version=3": 502} {
		if code, _ := get(h, query); code != want {
			t.Errorf("%q: %d, want %d", query, code, want)
		}
	}
	release.Close()
	if code, _ := get(NewClientConfigHandler(clientconfig.NewSource(release.URL), zap.NewNop()), "version=1"); code != 502 {
		t.Errorf("release down: %d", code)
	}
}
