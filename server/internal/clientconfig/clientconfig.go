// Package clientconfig answers which feature switches and data overrides a
// client had, from the client config version its events carry (APM-29).
//
// The contents belong to ozx_release: Source reads its published history and
// keeps it in memory for a short time only; nothing is stored here. The
// format and the rules are ozx_base's (Documents/Shared/ClientConfig.md,
// ClientConfigResolver). Arms are never computed here: which arm an install
// got is what the client reported.
package clientconfig

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Config is one published client config (schema 1).
type Config struct {
	Version     int          `json:"version"`
	Features    []Feature    `json:"features"`
	Overrides   []Override   `json:"overrides"`
	Experiments []Experiment `json:"experiments"`
}

// Conditions say which clients an entry is for: both versions inclusive,
// empty = no bound; Countries nil = every country.
type Conditions struct {
	Countries  []string `json:"countries"`
	MinVersion string   `json:"minVersion"`
	MaxVersion string   `json:"maxVersion"`
}

type Feature struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	Conditions
}

type Override struct {
	DataType string          `json:"dataType"`
	ID       string          `json:"id"`
	Patch    json.RawMessage `json:"patch"`
	Conditions
}

type Experiment struct {
	ID   string `json:"id"`
	Arms []Arm  `json:"arms"`
	Conditions
}

type Arm struct {
	ID        string     `json:"id"`
	Features  []Feature  `json:"features"`
	Overrides []Override `json:"overrides"`
}

// Client is what an event says about the client that sent it.
type Client struct {
	AppVersion string
	Country    string            // "" = the client did not know its country
	Arms       map[string]string // experiment id -> arm id, as reported
}

// EffectiveFeature is one switch the config set for the client. Source is
// "" for the config itself, else "<experiment>:<arm>".
type EffectiveFeature struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	Source  string `json:"source"`
}

// EffectiveOverride is one data override for the client, in the order
// applied (a later one wins on the same field).
type EffectiveOverride struct {
	DataType string          `json:"data_type"`
	ID       string          `json:"id"`
	Patch    json.RawMessage `json:"patch"`
	Source   string          `json:"source"`
}

// Effective is the part of a config that was for one client.
type Effective struct {
	Features  []EffectiveFeature  `json:"features"`
	Overrides []EffectiveOverride `json:"overrides"`
	// Notes: what could not be decided or does not fit the config.
	Notes []string `json:"notes"`
}

// Resolve picks what c says for client, as the game does: entries for the
// client's country and version, then the arms' entries, which have the last
// word. Features without an entry had the build's default and are not listed.
func Resolve(c *Config, client Client) Effective {
	eff := Effective{Features: []EffectiveFeature{}, Overrides: []EffectiveOverride{}, Notes: []string{}}
	country := client.Country
	if !validCountry(country) {
		country = ""
	}
	at := map[string]int{}
	overridesRefused := false
	note := func(format string, args ...interface{}) { eff.Notes = append(eff.Notes, fmt.Sprintf(format, args...)) }

	add := func(features []Feature, overrides []Override, source string) {
		for _, f := range features {
			if !inCountry(f.Countries, country) {
				continue
			}
			ok, err := inRange(client.AppVersion, f.MinVersion, f.MaxVersion)
			if err != nil {
				note("feature %s is limited to some versions and version %q cannot be compared: ignored", f.ID, client.AppVersion)
				continue
			}
			if !ok {
				continue
			}
			e := EffectiveFeature{ID: f.ID, Enabled: f.Enabled, Source: source}
			if i, seen := at[f.ID]; seen {
				eff.Features[i] = e
				continue
			}
			at[f.ID] = len(eff.Features)
			eff.Features = append(eff.Features, e)
		}
		for _, o := range overrides {
			if !inCountry(o.Countries, country) {
				continue
			}
			ok, err := inRange(client.AppVersion, o.MinVersion, o.MaxVersion)
			if err != nil {
				overridesRefused = true
				continue
			}
			if ok {
				eff.Overrides = append(eff.Overrides, EffectiveOverride{DataType: o.DataType, ID: o.ID, Patch: o.Patch, Source: source})
			}
		}
	}

	add(c.Features, c.Overrides, "")
	known := map[string]bool{}
	for _, x := range c.Experiments { // the config's order, as the game applies them
		known[x.ID] = true
		armID, takesPart := client.Arms[x.ID]
		if !takesPart {
			continue
		}
		found := false
		for _, a := range x.Arms {
			if a.ID == armID {
				add(a.Features, a.Overrides, x.ID+":"+a.ID)
				found = true
				break
			}
		}
		if !found {
			note("experiment %s has no arm %s in this version", x.ID, armID)
		}
	}
	for _, id := range sortedKeys(client.Arms) {
		if !known[id] {
			note("experiment %s is not in this version", id)
		}
	}
	if overridesRefused {
		// The game uses all of its overrides or none.
		eff.Overrides = []EffectiveOverride{}
		note("overrides are limited to some versions and version %q cannot be compared: none was used", client.AppVersion)
	}
	return eff
}

// validCountry: two upper-case letters; XX is a CDN's "not known".
func validCountry(s string) bool {
	return len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z' && s != "XX"
}

func inCountry(countries []string, country string) bool {
	if countries == nil {
		return true
	}
	for _, c := range countries {
		if country != "" && c == country {
			return true
		}
	}
	return false
}

// inRange compares like ozx_base's ClientVersion: number by number, a missing one is 0.
func inRange(version, min, max string) (bool, error) {
	for _, bound := range []struct {
		value string
		sign  int // the comparison result that is outside
	}{{min, -1}, {max, 1}} {
		if bound.value == "" {
			continue
		}
		c, err := compareVersions(version, bound.value)
		if err != nil {
			return false, err
		}
		if c == bound.sign {
			return false, nil
		}
	}
	return true, nil
}

func compareVersions(a, b string) (int, error) {
	left, err := parseVersion(a)
	if err != nil {
		return 0, err
	}
	right, err := parseVersion(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < len(left) || i < len(right); i++ {
		var l, r uint64
		if i < len(left) {
			l = left[i]
		}
		if i < len(right) {
			r = right[i]
		}
		if l < r {
			return -1, nil
		}
		if l > r {
			return 1, nil
		}
	}
	return 0, nil
}

func parseVersion(s string) ([]uint64, error) {
	parts := strings.Split(strings.TrimSpace(s), ".")
	out := make([]uint64, len(parts))
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil || n > math.MaxInt32 {
			return nil, fmt.Errorf("version %q is not dot-separated numbers", s)
		}
		out[i] = n
	}
	return out, nil
}
