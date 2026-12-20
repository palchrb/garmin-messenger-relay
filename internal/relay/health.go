package relay

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"
)

// garminUnhealthyAfter is how long the Garmin SignalR connection may be down
// before /healthz reports unhealthy. It matches the disconnect alert.
const garminUnhealthyAfter = 5 * time.Minute

// health tracks the Garmin SignalR connection for /healthz.
type health struct {
	mu        sync.Mutex
	connected bool
	downSince time.Time // when the connection was last lost (or the relay started)
	now       func() time.Time
}

func newHealth(now func() time.Time) *health {
	if now == nil {
		now = time.Now
	}
	return &health{downSince: now(), now: now}
}

func (h *health) setConnected(up bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if up == h.connected {
		return
	}
	h.connected = up
	if !up {
		h.downSince = h.now()
	}
}

// HealthStatus is the /healthz response body.
type HealthStatus struct {
	Status string `json:"status"` // "ok", "degraded" or "unhealthy"
	Garmin string `json:"garmin"` // "connected" or "disconnected"
	// DownSeconds is how long Garmin has been disconnected (0 when connected).
	DownSeconds int `json:"down_seconds,omitempty"`
}

func (h *health) status() (HealthStatus, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.connected {
		return HealthStatus{Status: "ok", Garmin: "connected"}, http.StatusOK
	}
	down := h.now().Sub(h.downSince)
	s := HealthStatus{Status: "degraded", Garmin: "disconnected", DownSeconds: int(down.Seconds())}
	if down >= garminUnhealthyAfter {
		s.Status = "unhealthy"
		return s, http.StatusServiceUnavailable
	}
	return s, http.StatusOK
}

func (h *health) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	s, code := h.status()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(s)
}

// serveHealth serves /healthz on listen until ctx is cancelled. A failure to
// bind is logged, not fatal: the relay works fine without its health endpoint.
func serveHealth(ctx context.Context, listen string, h *health, log *slog.Logger) {
	mux := http.NewServeMux()
	mux.Handle("/healthz", h)
	srv := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		log.Warn("Health endpoint disabled: cannot listen", "listen", listen, "err", err)
		return
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	log.Info("Health endpoint listening", "url", HealthURL(listen))
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Warn("Health endpoint stopped", "err", err)
	}
}

// HealthURL returns the local /healthz URL for a listen address such as
// "127.0.0.1:8090" or ":8090"; wildcard hosts become 127.0.0.1.
func HealthURL(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		host, port = "", "8090"
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz"
}
