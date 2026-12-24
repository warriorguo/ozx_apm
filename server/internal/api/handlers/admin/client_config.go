package admin

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/warriorguo/ozx_apm/server/internal/clientconfig"
	"github.com/warriorguo/ozx_apm/server/internal/models"
)

// ClientConfigHandler shows the switches and values a client had (APM-29).
type ClientConfigHandler struct {
	source *clientconfig.Source // nil: not configured
	logger *zap.Logger
}

func NewClientConfigHandler(source *clientconfig.Source, logger *zap.Logger) *ClientConfigHandler {
	return &ClientConfigHandler{source: source, logger: logger}
}

// clientConfigResponse. Status: ok; ambiguous (no env given and Envs all have
// this version); not_found; not_configured.
type clientConfigResponse struct {
	Status      string                  `json:"status"`
	Version     int                     `json:"version"`
	Env         string                  `json:"env,omitempty"`
	EnvReported bool                    `json:"env_reported"` // false: the only environment with this version
	Envs        []string                `json:"envs,omitempty"`
	PublishedAt string                  `json:"published_at,omitempty"`
	Effective   *clientconfig.Effective `json:"effective,omitempty"`
	Config      json.RawMessage         `json:"config,omitempty"` // as published
}

// Get: GET /api/client-config?version=N[&env=E][&app_version=V][&country=CC][&arm=EXPERIMENT:ARM ...]
// -> version N as ozx_release published it, and the part that was for this client.
func (h *ClientConfigHandler) Get(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	version, err := strconv.Atoi(q.Get("version"))
	if err != nil || version <= 0 {
		http.Error(w, "version must be a positive number", http.StatusBadRequest)
		return
	}
	if len(q["arm"]) > models.MaxContextKeys {
		http.Error(w, "too many arms", http.StatusBadRequest)
		return
	}
	arms := map[string]string{}
	for _, a := range q["arm"] {
		experiment, arm, ok := strings.Cut(a, ":")
		if !ok || experiment == "" || arm == "" {
			http.Error(w, "arm must be experiment:arm", http.StatusBadRequest)
			return
		}
		arms[experiment] = arm
	}
	resp := clientConfigResponse{Version: version}
	if h.source == nil {
		resp.Status = "not_configured"
		writeJSON(w, resp)
		return
	}
	env := q.Get("env")
	found, err := h.source.Find(r.Context(), env, version)
	if err != nil {
		h.logger.Warn("client config history not read", zap.Error(err))
		http.Error(w, "ozx_release cannot be read", http.StatusBadGateway)
		return
	}
	switch len(found) {
	case 0:
		resp.Status = "not_found"
	case 1:
		config, err := found[0].Parse()
		if err != nil {
			h.logger.Error("client config not understood", zap.Error(err))
			http.Error(w, "the published config cannot be parsed", http.StatusBadGateway)
			return
		}
		effective := clientconfig.Resolve(config, clientconfig.Client{AppVersion: q.Get("app_version"), Country: q.Get("country"), Arms: arms})
		resp.Status, resp.Env, resp.EnvReported = "ok", found[0].Env, env != ""
		resp.PublishedAt, resp.Effective, resp.Config = found[0].At, &effective, found[0].Raw
	default:
		resp.Status = "ambiguous"
		for _, p := range found {
			resp.Envs = append(resp.Envs, p.Env)
		}
	}
	writeJSON(w, resp)
}
