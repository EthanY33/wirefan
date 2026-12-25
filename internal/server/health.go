package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/EthanY33/wirefan/internal/store"
)

type HealthHandler struct {
	draining atomic.Bool
}

func NewHealthHandler() *HealthHandler { return &HealthHandler{} }

func (h *HealthHandler) SetDraining(d bool) { h.draining.Store(d) }

// Draining reports whether SetDraining(true) has been called.
func (h *HealthHandler) Draining() bool { return h.draining.Load() }

func (h *HealthHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.draining.Load() {
		http.Error(w, "draining", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// readyKeyID is the key /v1/ready looks up. Key ids are ULIDs, so no key has
// this one.
const readyKeyID = "ready"

// readyTimeout is how long /v1/ready gives the key store to answer.
const readyTimeout = time.Second

// NewReadyHandler returns the handler for /v1/ready, which says whether new
// clients can be let in. /v1/health cannot say that: it never asks the key
// store, and while the store cannot answer, /v1/connect refuses everybody. So
// this runs the lookup /v1/connect runs, for a key that does not exist, and then
// reads a key that does. SQLite answers the lookup from its index on ids, so on
// its own that would still pass when the table with the keys is damaged.
func NewReadyHandler(s store.Store, draining func() bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if draining() {
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
		defer cancel()
		_, err := s.LookupKey(ctx, readyKeyID)
		if errors.Is(err, store.ErrKeyNotFound) {
			err = s.Probe(ctx)
		}
		if err != nil {
			// A caller that went away is not a store fault; see the same branch
			// in UpgradeHandler.ServeHTTP.
			if r.Context().Err() == nil {
				slog.Error("ready: lookup key", "err", err)
			}
			http.Error(w, "key store unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready"))
	}
}
