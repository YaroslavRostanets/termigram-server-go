// Package health — GET /health для HEALTHCHECK контейнера: 200, лише якщо сервер може обслуговувати клієнтів.
package health

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/uptrace/bun"

	"termigram-server/internal/logger"
	"termigram-server/internal/mqtt"
)

type Server struct{ http *http.Server }

func NewServer(port string, gateway *mqtt.Gateway, d *bun.DB, client *redis.Client) *Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		status := map[string]bool{"mqtt": gateway.Ready(), "database": d.PingContext(ctx) == nil}
		if client != nil {
			status["redis"] = client.Ping(ctx).Err() == nil
		}
		code := http.StatusOK
		for _, ok := range status {
			if !ok {
				code = http.StatusServiceUnavailable
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(status)
	})
	return &Server{&http.Server{Addr: ":" + port, Handler: mux, ReadHeaderTimeout: 5 * time.Second}}
}

func (s *Server) Start() error {
	listener, err := net.Listen("tcp", s.http.Addr)
	if err != nil {
		return err
	}
	logger.Info("[SERVER] HTTP running on %s", listener.Addr())
	go func() {
		if err := s.http.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			logger.Error("[SERVER] HTTP stopped: %v", err)
		}
	}()
	return nil
}

func (s *Server) Stop(ctx context.Context) error { return s.http.Shutdown(ctx) }
