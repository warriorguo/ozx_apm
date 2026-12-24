package integration

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"go.uber.org/zap"

	"github.com/warriorguo/ozx_apm/server/internal/api"
	"github.com/warriorguo/ozx_apm/server/internal/config"
	"github.com/warriorguo/ozx_apm/server/internal/models"
	"github.com/warriorguo/ozx_apm/server/internal/storage"
)

// APM-29's acceptance: two devices of different arms each report the same
// exception; it splits by arm and country, and each occurrence leads to the
// values that device ran with.
func TestAPM29_ArmsAndTheirValues(t *testing.T) {
	e := setupAPM9(t, false)
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"environments":{"prod":{"history":[{"version":7,"config":{"schema":1,"version":7,
			"features":[{"id":"coop","enabled":false},{"id":"coop","enabled":true,"countries":["PH"]}],
			"experiments":[{"id":"alpha_hp","arms":[{"id":"control","weight":50},
				{"id":"soft","weight":50,"overrides":[{"dataType":"EnemyData","id":"alien","patch":{"stats":{"hp":4000}}}]}]}]}}]}}}`))
	}))
	defer release.Close()
	admin := api.NewAdminRouter(&config.Config{ReleaseConfigURL: release.URL}, storage.NewRepository(e.client, zap.NewNop()), zap.NewNop())

	device := func(session, country, arm string, fps float64) []string {
		boot := map[string]string{"client_config_version": "7", "client_config_env": "prod", "country": country, "exp.alpha_hp": arm}
		return []string{
			// Before the config is known: no keys yet.
			e.ev("perf_sample", session, "1.0", 0, map[string]interface{}{"fps": 60, "frame_time_ms": 16}),
			e.ev("perf_sample", session, "1.0", 1000, map[string]interface{}{"fps": fps, "frame_time_ms": 1000 / fps, "ctx": boot}),
			e.ev("exception", session, "1.0", 2000, map[string]interface{}{
				"fingerprint": "f", "message": "NullReferenceException: x", "stack": "Game.A.B () (at A.cs:1)", "count": 1, "ctx": boot}),
		}
	}
	events := append(device("s1", "US", "control", 30), device("s2", "PH", "soft", 50)...)
	events = append(events, e.ev("crash", "s2", "1.0", 3000, map[string]interface{}{
		"crash_type": "native", "fingerprint": "c", "stack": "#00 pc 0001 libil2cpp.so",
		"ctx": map[string]string{"client_config_version": "7", "client_config_env": "prod", "country": "PH", "exp.alpha_hp": "soft"}}))
	e.ingest(t, events)

	var health models.SessionHealthResponse
	e.get(t, "/api/health/sessions", url.Values{"key": {"exp.alpha_hp"}}, &health)
	rows := map[string]models.SessionHealthRow{}
	for _, r := range health.Rows {
		rows[r.Value] = r
	}
	if c, s := rows["control"], rows["soft"]; c.Sessions != 1 || c.CrashedSessions != 0 || c.Exceptions != 1 ||
		s.Sessions != 1 || s.CrashedSessions != 1 || s.Exceptions != 1 {
		t.Errorf("health by arm: %+v", health.Rows)
	}
	e.get(t, "/api/health/sessions", url.Values{"key": {"exp.alpha_hp"}, "ctx": {"country:US"}}, &health)
	if len(health.Rows) != 1 || health.Rows[0].Value != "control" {
		t.Errorf("health by arm in US: %+v", health.Rows)
	}
	var fps models.ContextDistribution
	e.get(t, "/api/context/distribution", url.Values{"key": {"exp.alpha_hp"}, "metric": {"fps"}}, &fps)
	p50 := map[string]float64{}
	for _, r := range fps.Rows {
		p50[r.Value] = r.P50
	}
	if p50["control"] != 30 || p50["soft"] != 50 {
		t.Errorf("fps by arm: %+v", fps.Rows)
	}

	var groups models.ExceptionListResponse
	e.get(t, "/api/exceptions", nil, &groups)
	if len(groups.Exceptions) != 1 || groups.Exceptions[0].Count != 2 {
		t.Fatalf("exception groups: %+v", groups.Exceptions)
	}
	for arm, want := range map[string]struct {
		coop      bool
		overrides int
	}{"control": {false, 0}, "soft": {true, 1}} {
		var occ models.ExceptionOccurrencesResponse
		e.get(t, "/api/exceptions/occurrences", url.Values{"fingerprint": {groups.Exceptions[0].Fingerprint}, "ctx": {"exp.alpha_hp:" + arm}}, &occ)
		if len(occ.Occurrences) != 1 {
			t.Fatalf("%s: %d occurrences", arm, len(occ.Occurrences))
		}
		ctx := occ.Occurrences[0].Context
		var got struct {
			Status    string `json:"status"`
			Effective struct {
				Features []struct {
					Enabled bool `json:"enabled"`
				} `json:"features"`
				Overrides []struct{} `json:"overrides"`
			} `json:"effective"`
		}
		getAdmin(t, admin, "/api/client-config", url.Values{"version": {ctx["client_config_version"]}, "env": {ctx["client_config_env"]},
			"app_version": {occ.Occurrences[0].AppVersion}, "country": {ctx["country"]}, "arm": {"alpha_hp:" + ctx["exp.alpha_hp"]}}, &got)
		if got.Status != "ok" || len(got.Effective.Features) != 1 || got.Effective.Features[0].Enabled != want.coop || len(got.Effective.Overrides) != want.overrides {
			t.Errorf("%s ran with %+v, want %+v", arm, got, want)
		}
	}
}
