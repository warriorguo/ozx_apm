package clientconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"
)

const (
	cacheTTL     = time.Minute
	retryAfter   = 10 * time.Second
	fetchTimeout = 5 * time.Second
	// maxBody bounds ozx_release's data.json (every published version of both environments).
	maxBody = 32 << 20
)

// ErrUnavailable: ozx_release could not be read and no earlier copy is in memory.
var ErrUnavailable = errors.New("ozx_release cannot be read")

// Published is one version as ozx_release published it.
type Published struct {
	Env     string
	Version int
	At      string
	Raw     json.RawMessage
}

// Parse reads the published config.
func (p Published) Parse() (*Config, error) {
	var c Config
	if err := json.Unmarshal(p.Raw, &c); err != nil {
		return nil, fmt.Errorf("%s v%d: %w", p.Env, p.Version, err)
	}
	return &c, nil
}

// Source reads the publishing history of ozx_release (the data.json of its
// read-only page). Safe for concurrent use.
type Source struct {
	url    string
	client *http.Client
	now    func() time.Time

	mu      sync.Mutex
	byEnv   map[string]map[int]Published
	nextTry time.Time
	lastErr error
}

// NewSource returns nil for an empty url: the feature is off.
func NewSource(url string) *Source {
	if url == "" {
		return nil
	}
	return &Source{url: url, client: &http.Client{Timeout: fetchTimeout}, now: time.Now}
}

// Find returns the environments' configs of this version, by environment
// name; env "" = any. Versions are numbered per environment, so one number
// may name two configs.
func (s *Source) Find(ctx context.Context, env string, version int) ([]Published, error) {
	byEnv, err := s.history()
	if err != nil {
		return nil, err
	}
	found := []Published{}
	for name, versions := range byEnv {
		if p, ok := versions[version]; ok && (env == "" || env == name) {
			found = append(found, p)
		}
	}
	sort.Slice(found, func(a, b int) bool { return found[a].Env < found[b].Env })
	return found, ctx.Err()
}

// history returns the cached history, read again when it is older than
// cacheTTL. When that fails the copy in memory is used: a published version
// never changes, only new ones are missing from it. One request at a time;
// the others wait for it (at most fetchTimeout). It does not use a caller's
// context: one closed tab would fail the read for all that wait.
func (s *Source) history() (map[string]map[int]Published, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.now().Before(s.nextTry) {
		if s.byEnv == nil {
			return nil, s.lastErr
		}
		return s.byEnv, nil
	}
	byEnv, err := s.fetch()
	if err != nil {
		s.nextTry = s.now().Add(retryAfter)
		s.lastErr = fmt.Errorf("%w: %v", ErrUnavailable, err)
		if s.byEnv == nil {
			return nil, s.lastErr
		}
		return s.byEnv, nil
	}
	s.byEnv, s.nextTry, s.lastErr = byEnv, s.now().Add(cacheTTL), nil
	return byEnv, nil
}

func (s *Source) fetch() (map[string]map[int]Published, error) {
	resp, err := s.client.Get(s.url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("larger than %d bytes", maxBody)
	}
	var doc struct {
		Environments map[string]struct {
			History []struct {
				Version int             `json:"version"`
				At      string          `json:"at"`
				Config  json.RawMessage `json:"config"`
			} `json:"history"`
		} `json:"environments"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	if doc.Environments == nil {
		return nil, errors.New("no environments in the answer")
	}
	byEnv := map[string]map[int]Published{}
	for env, e := range doc.Environments {
		byEnv[env] = map[int]Published{}
		for _, h := range e.History {
			byEnv[env][h.Version] = Published{Env: env, Version: h.Version, At: h.At, Raw: h.Config}
		}
	}
	return byEnv, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
