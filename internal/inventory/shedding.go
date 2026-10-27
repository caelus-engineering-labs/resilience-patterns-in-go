package inventory

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
)

// ShedConfig is everything about load shedding that is tuned from outside.
//
// Inventory works on Workers requests at once (see FaultConfig); the rest
// wait for a worker. Load shedding caps that wait: a request that arrives
// when MaxQueue others are already waiting is refused at once, with 503 and
// Retry-After, instead of joining a queue so long that its caller would time
// out in it anyway. Low-priority requests get a shorter queue, MaxQueueLow,
// so they are the first to go when inventory is busy.
type ShedConfig struct {
	MaxQueue    int `json:"max_queue"`     // requests allowed to wait for a worker; 0 turns shedding off
	MaxQueueLow int `json:"max_queue_low"` // the same, for X-Priority: low; 0 means low priority never waits
}

const (
	priorityHeader = "X-Priority"  // "low" for background work; anything else is normal
	shedHeader     = "X-Load-Shed" // on a 503, tells the caller it was shed, not broken
)

// Shedder decides whether to admit a request, given how many are waiting.
type Shedder struct {
	mu  sync.RWMutex
	cfg ShedConfig
}

func NewShedder(cfg ShedConfig) *Shedder { return &Shedder{cfg: cfg} }

func (s *Shedder) Get() ShedConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func (s *Shedder) Set(cfg ShedConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
}

// Admit says whether a request of this priority may go ahead, given how many
// are waiting for a worker and whether every worker is busy (so that this
// one would have to wait too). If not, it says why.
func (s *Shedder) Admit(priority string, waiting int, allBusy bool) (ok bool, why string) {
	cfg := s.Get()
	if cfg.MaxQueue <= 0 || !allBusy {
		return true, "" // shedding is off, or a worker is free: no waiting at all
	}
	limit := cfg.MaxQueue
	if priority == "low" {
		limit = min(cfg.MaxQueueLow, cfg.MaxQueue)
	}
	if waiting < limit {
		return true, ""
	}
	return false, fmt.Sprintf("all workers busy and %d already waiting, the most allowed to wait at %s priority is %d",
		waiting, priorityName(priority), limit)
}

func priorityName(p string) string {
	if p == "low" {
		return "low"
	}
	return "normal"
}

func shed(w http.ResponseWriter, why string) {
	w.Header().Set(shedHeader, "true")
	w.Header().Set("Retry-After", "1")
	writeError(w, http.StatusServiceUnavailable, fmt.Errorf("inventory is shedding load: %s", why))
}

func (s *Server) getShedding(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.shedder().Get())
}

func (s *Server) putShedding(w http.ResponseWriter, r *http.Request) {
	var cfg ShedConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil || cfg.MaxQueue < 0 || cfg.MaxQueueLow < 0 {
		writeError(w, http.StatusBadRequest, fmt.Errorf(`want {"max_queue": n, "max_queue_low": n}, n >= 0`))
		return
	}
	s.shedder().Set(cfg)
	if cfg.MaxQueue == 0 {
		log.Printf("load shedding OFF: any number of requests may wait for a worker")
	} else {
		log.Printf("load shedding ON: at most %d waiting for a worker (%d for low priority)", cfg.MaxQueue, min(cfg.MaxQueueLow, cfg.MaxQueue))
	}
	writeJSON(w, http.StatusOK, cfg)
}

// shedder returns s.Shedder, making an off one on first use if it is nil.
func (s *Server) shedder() *Shedder {
	s.shedOnce.Do(func() {
		if s.Shedder == nil {
			s.Shedder = NewShedder(ShedConfig{})
		}
	})
	return s.Shedder
}
