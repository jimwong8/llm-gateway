package httpserver

import (
	"context"
	"net/http"
	"time"
)

// WithChannelReloader wires the database-backed channel hot-reload function.
// It is provided by cmd/server (which owns the provider registry and the
// router), so the admin endpoint and the reconcile loop can apply channel
// freeze/unfreeze without restarting the gateway process.
func (s *Server) WithChannelReloader(fn func(ctx context.Context) (map[string]any, error)) *Server {
	s.channelReloader = fn
	return s
}

// adminChannelsReload re-reads the channels table and swaps the live channel
// set (provider registry + router bindings).
//
// Why this exists: health-checker (and the admin console) only mutate the
// database, while a running gateway loaded channels exactly once at startup.
// Before this endpoint, a freeze/unfreeze needed a manual `systemctl restart`.
// POST /admin/channels/reload now closes that loop; the gateway also runs it
// automatically from a signature-based reconcile loop (CHANNEL_RECONCILE_SEC).
func (s *Server) adminChannelsReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.channelReloader == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"success": false,
			"error":   "channel reloader not configured",
		})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	start := time.Now()
	summary, err := s.channelReloader(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   err.Error(),
		})
		return
	}
	out := map[string]any{
		"success":     true,
		"instance":    s.cfg.AppPort,
		"duration_ms": time.Since(start).Milliseconds(),
	}
	for k, v := range summary {
		out[k] = v
	}
	writeJSON(w, http.StatusOK, out)
}
