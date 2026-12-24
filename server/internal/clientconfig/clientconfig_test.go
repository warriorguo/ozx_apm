package clientconfig

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sample = `{
  "schema": 1, "version": 7,
  "features": [
    { "id": "coop", "enabled": false },
    { "id": "coop", "enabled": true, "countries": ["PH"] },
    { "id": "endless", "enabled": false, "maxVersion": "1.9" }
  ],
  "overrides": [
    { "dataType": "EnemyData", "id": "a", "patch": { "hp": 1.50 } },
    { "dataType": "EnemyData", "id": "b", "minVersion": "1.10", "patch": { "hp": 2 } }
  ],
  "experiments": [
    { "id": "alpha_hp", "arms": [
      { "id": "control", "weight": 50 },
      { "id": "soft", "weight": 50, "features": [ { "id": "coop", "enabled": false } ],
        "overrides": [ { "dataType": "EnemyData", "id": "a", "patch": { "hp": 3 } } ] } ] }
  ]
}`

func mustConfig(t *testing.T, s string) *Config {
	t.Helper()
	c, err := Published{Raw: json.RawMessage(s)}.Parse()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func summary(e Effective) string {
	var parts []string
	for _, f := range e.Features {
		on := "off"
		if f.Enabled {
			on = "on"
		}
		parts = append(parts, f.ID+"="+on+"@"+f.Source)
	}
	for _, o := range e.Overrides {
		parts = append(parts, o.DataType+"/"+o.ID+string(o.Patch)+"@"+o.Source)
	}
	return strings.Join(parts, " ")
}

func TestResolve(t *testing.T) {
	c := mustConfig(t, sample)
	for _, tc := range []struct {
		name, want string
		client     Client
		notes      int
	}{
		{"unknown country matches no country entry", `coop=off@ endless=off@ EnemyData/a{ "hp": 1.50 }@`, Client{AppVersion: "1.2"}, 0},
		{"country, and 1.10 is above 1.9", `coop=on@ EnemyData/a{ "hp": 1.50 }@ EnemyData/b{ "hp": 2 }@`, Client{AppVersion: "1.10", Country: "PH"}, 0},
		{"1.9 is 1.9.0", `coop=on@ endless=off@ EnemyData/a{ "hp": 1.50 }@`, Client{AppVersion: "1.9.0", Country: "PH"}, 0},
		{"the arm has the last word", `coop=off@alpha_hp:soft endless=off@ EnemyData/a{ "hp": 1.50 }@ EnemyData/a{ "hp": 3 }@alpha_hp:soft`,
			Client{AppVersion: "1.2", Country: "PH", Arms: map[string]string{"alpha_hp": "soft"}}, 0},
		{"control changes nothing", `coop=off@ endless=off@ EnemyData/a{ "hp": 1.50 }@`,
			Client{AppVersion: "1.2", Country: "US", Arms: map[string]string{"alpha_hp": "control"}}, 0},
		{"arm and experiment the version does not have", `coop=off@ endless=off@ EnemyData/a{ "hp": 1.50 }@`,
			Client{AppVersion: "1.2", Arms: map[string]string{"alpha_hp": "gone", "other": "x"}}, 2},
		{"unreadable version: ranged feature ignored, no override at all", `coop=off@`, Client{AppVersion: "1.2-dev"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Resolve(c, tc.client)
			if summary(got) != tc.want || len(got.Notes) != tc.notes {
				t.Errorf("got  %s %q\nwant %s, %d notes", summary(got), got.Notes, tc.want, tc.notes)
			}
		})
	}
}

func TestResolve_XXIsNotACountry(t *testing.T) {
	c := mustConfig(t, `{"version":1,"features":[{"id":"coop","enabled":true,"countries":["XX"]}]}`)
	if got := Resolve(c, Client{AppVersion: "1", Country: "XX"}); len(got.Features) != 0 {
		t.Errorf("%+v", got)
	}
}

func TestSource(t *testing.T) {
	var fail atomic.Bool
	var calls atomic.Int32
	body := `{"environments":{"staging":{"history":[{"version":1,"at":"2026-12-24T15:11:27Z","config":{"version":1}},{"version":2,"config":{"version":2}}]},"prod":{"history":[{"version":1,"config":{"version":1}}]}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if fail.Load() {
			w.WriteHeader(500)
			return
		}
		w.Write([]byte(body))
	}))
	defer srv.Close()
	now := time.Unix(1000, 0)
	s := NewSource(srv.URL)
	s.now = func() time.Time { return now }
	envs := func(env string, version int) []string {
		t.Helper()
		found, err := s.Find(context.Background(), env, version)
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, p := range found {
			names = append(names, p.Env)
		}
		return names
	}

	fail.Store(true)
	if _, err := s.Find(context.Background(), "", 1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if _, err := s.Find(context.Background(), "", 1); !errors.Is(err, ErrUnavailable) || calls.Load() != 1 {
		t.Fatalf("a failure is not retried at once: err = %v, %d calls", err, calls.Load())
	}
	fail.Store(false)
	now = now.Add(retryAfter)
	if got := envs("", 1); !reflect.DeepEqual(got, []string{"prod", "staging"}) {
		t.Errorf("v1 in %v", got)
	}
	if got := envs("staging", 1); !reflect.DeepEqual(got, []string{"staging"}) {
		t.Errorf("staging v1 in %v", got)
	}
	if got := envs("", 9); len(got) != 0 {
		t.Errorf("v9 in %v", got)
	}
	if calls.Load() != 2 {
		t.Errorf("%d calls, want the cache used", calls.Load())
	}
	// Down later: the copy in memory still answers.
	fail.Store(true)
	now = now.Add(cacheTTL)
	if got := envs("", 2); !reflect.DeepEqual(got, []string{"staging"}) || calls.Load() != 3 {
		t.Errorf("stale: v2 in %v, %d calls", got, calls.Load())
	}
	if NewSource("") != nil {
		t.Error("an empty url is off")
	}
}
