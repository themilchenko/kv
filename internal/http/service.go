// Package httpd provides the HTTP server for accessing the distributed key-value store.
// It also provides the endpoint for other nodes to join an existing cluster.
package httpd

import (
	"encoding/json"
	"log"
	"net"
	"net/http"
	"strconv"

	store "github.com/themilchenko/kv/internal/storage"
)

// Store is the interface Raft-backed key-value stores must implement.
type Store interface {
	// Get returns the value for the given key.
	Get(key string) (string, error)

	// GetAll returns all keys ordered by key id and limited with limit parameter.
	GetAll(limit uint64) map[string]string

	// Set sets the value for the given key, via distributed consensus.
	Set(key, value string) error

	// Delete removes the given key, via distributed consensus.
	Delete(key string) error

	// Join joins the node, identitifed by nodeID and reachable at addr, to the cluster.
	Join(nodeID string, addr string) error

	// Show who is me, the leader, and followers
	Status() (store.StoreStatus, error)

	// IsActive returns if the actual cluster is active.
	IsClusterActive() bool
}

// Service provides HTTP service.
type Service struct {
	addr string
	ln   net.Listener

	store Store
}

// New returns an uninitialized HTTP service.
func New(addr string, store Store) *Service {
	return &Service{
		addr:  addr,
		store: store,
	}
}

// Start starts the service.
func (s *Service) Start() error {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /join", s.handleJoin)
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /keys", s.handleKeysGet)
	mux.HandleFunc("GET /key/{name}", s.handleKeyGet)
	mux.HandleFunc("DELETE /key/{name}", requireActiveCluster(s.store, s.handleKeyDelete))
	mux.HandleFunc("POST /key", requireActiveCluster(s.store, s.handleKeyPost))

	server := http.Server{
		Handler: mux,
	}

	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	s.ln = ln

	go func() {
		err := server.Serve(s.ln)
		if err != nil {
			log.Fatalf("HTTP serve: %s", err)
		}
	}()

	return nil
}

// Close closes the service.
func (s *Service) Close() {
	s.ln.Close()
}

func (s *Service) handleJoin(w http.ResponseWriter, r *http.Request) {
	m := map[string]string{}
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	if len(m) != 2 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	remoteAddr, ok := m["addr"]
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	nodeID, ok := m["id"]
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	if err := s.store.Join(nodeID, remoteAddr); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		w.WriteHeader(http.StatusMethodNotAllowed)
	}

	status, err := s.store.Status()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Set the Content-Type header to application/json
	w.Header().Set("Content-Type", "application/json")

	// Encode the response struct to JSON
	statusJson, err := json.Marshal(status)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// write it to the response writer
	_, err = w.Write(statusJson)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
}

func (s *Service) handleKeysGet(w http.ResponseWriter, r *http.Request) {
	qLimit := r.URL.Query().Get("limit")
	var limit uint64 = 0

	if qLimit != "" {
		parsed, err := strconv.ParseUint(qLimit, 10, 64)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}

		limit = parsed
	}

	json.NewEncoder(w).Encode(s.store.GetAll(limit))
}

func (s *Service) handleKeyGet(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("name")
	if key == "" {
		http.Error(w, "missing key", http.StatusBadRequest)
		return
	}

	value, err := s.store.Get(key)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	json.NewEncoder(w).Encode(map[string]string{key: value})
}

func (s *Service) handleKeyDelete(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("name")
	if key == "" {
		http.Error(w, "missing key", http.StatusBadRequest)
		return
	}

	if err := s.store.Delete(key); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
}

func (s *Service) handleKeyPost(w http.ResponseWriter, r *http.Request) {
	m := map[string]string{}
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	for k, v := range m {
		if err := s.store.Set(k, v); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
}

// Addr returns the address on which the Service is listening
func (s *Service) Addr() net.Addr {
	return s.ln.Addr()
}

func (s *Service) IsClusterActive() bool {
	return s.store.IsClusterActive()
}

func requireActiveCluster(store Store, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !store.IsClusterActive() {
			http.Error(w, "cluster not active (not leader)", http.StatusServiceUnavailable)
			return
		}
		next(w, r)
	}
}
