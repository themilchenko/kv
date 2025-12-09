// Package store provides a simple distributed key-value store. The keys and
// associated values are changed via distributed consensus, meaning that the
// values are changed only when a majority of nodes in the cluster agree on
// the new value.
//
// Distributed consensus is provided via the Raft algorithm, specifically the
// Hashicorp implementation.
package storage

import (
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/hashicorp/raft-wal"
	pb "github.com/themilchenko/kv/proto"
)

const (
	retainSnapshotCount        = 2
	raftTimeout                = 10 * time.Second
	defaultLimitSize    uint64 = 10
)

type Command struct {
	Op    string `json:"op,omitempty"`
	Key   string `json:"key,omitempty"`
	Value string `json:"value,omitempty"`
}

// Node represents a node in the cluster.
type Node struct {
	ID      string `json:"id"`
	Address string `json:"address"`
}

// StoreStatus is the Status a Store returns.
type StoreStatus struct {
	Me        Node   `json:"me"`
	Leader    Node   `json:"leader"`
	Followers []Node `json:"followers"`
}

type StoreOpts struct {
	ClusterAcitve bool
	SnapDir       string
	WalDir        string
	RaftBind      string
	GrpcBind      string
}

// Store is a simple key-value store, where all changes are made via Raft consensus.
type Store struct {
	mu sync.Mutex

	opts StoreOpts

	// m is a key-value store for the system.
	m map[string]string

	// lastApplied stores last applied index from source cluster.
	LastApplied uint64

	// raft is the consensus mechanism.
	raft *raft.Raft

	Snapshots *raft.FileSnapshotStore
	Wal       *wal.WAL

	clusterActive bool

	logger *log.Logger
}

// New returns a new Store.
func New(opts StoreOpts) *Store {
	return &Store{
		clusterActive: opts.ClusterAcitve,
		opts:          opts,
		m:             make(map[string]string),
		logger:        log.New(os.Stderr, "[store] ", log.LstdFlags),
	}
}

func (s *Store) LeaderCh() <-chan bool {
	return s.raft.LeaderCh()
}

func (s *Store) IsClusterActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clusterActive
}

func (s *Store) SetClusterActive(active bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	if s.clusterActive != active {
		s.logger.Printf("cluster active state changed: %v -> %v", !active, active)
		changed = true
	}
	s.clusterActive = active
	return changed
}

func (s *Store) LastAppliedIndex() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.LastApplied
}

// Open opens the store. If enableSingle is set, and there are no existing peers,
// then this node becomes the first node, and therefore leader, of the cluster.
// localID should be the server identifier for this node.
func (s *Store) Open(enableSingle bool, localID string) error {
	// Setup Raft configuration.
	config := raft.DefaultConfig()
	config.LocalID = raft.ServerID(localID)

	// Setup Raft communication.
	addr, err := net.ResolveTCPAddr("tcp", s.opts.RaftBind)
	if err != nil {
		return err
	}
	transport, err := raft.NewTCPTransport(s.opts.RaftBind, addr, 3, 10*time.Second, os.Stderr)
	if err != nil {
		return err
	}

	// Create the snapshot store. This allows the Raft to truncate the log.
	snapshots, err := raft.NewFileSnapshotStore(s.opts.SnapDir, retainSnapshotCount, os.Stderr)
	if err != nil {
		return fmt.Errorf("file snapshot store: %s", err)
	}
	s.Snapshots = snapshots

	// Create WAL store.
	wal, err := wal.Open(s.opts.WalDir)
	if err != nil {
		return fmt.Errorf("failed to create wal store: %w", err)
	}
	s.Wal = wal

	// Instantiate the Raft systems.
	r, err := raft.NewRaft(config, (*fsm)(s), wal, wal, snapshots, transport)
	if err != nil {
		return fmt.Errorf("new raft: %s", err)
	}
	s.raft = r

	if err := s.loadLastApplied(); err != nil {
		s.logger.Printf("no previous last_applied found: %v", err)
	}

	if enableSingle {
		configuration := raft.Configuration{
			Servers: []raft.Server{
				{
					ID:      config.LocalID,
					Address: transport.LocalAddr(),
				},
			},
		}
		if err := r.BootstrapCluster(configuration).Error(); err != nil {
			return err
		}
	}

	return nil
}

// Get returns the value for the given key.
func (s *Store) Get(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[key], nil
}

func (s *Store) GetAll(limit uint64) map[string]string {
	if limit == 0 {
		limit = defaultLimitSize
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	collected := slices.Collect(maps.Keys(s.m))
	slices.Sort(collected)

	res := make(map[string]string, limit)

	var cur uint64 = 0
	for _, v := range collected {
		if cur == limit {
			break
		}

		res[v] = s.m[v]
		cur++
	}

	return res
}

// Set sets the value for the given key.
func (s *Store) Set(key, value string) error {
	if s.raft.State() != raft.Leader {
		return fmt.Errorf("not leader")
	}

	c := &Command{
		Op:    "set",
		Key:   key,
		Value: value,
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}

	f := s.raft.Apply(b, raftTimeout)
	return f.Error()
}

// Delete deletes the given key.
func (s *Store) Delete(key string) error {
	if s.raft.State() != raft.Leader {
		return fmt.Errorf("not leader")
	}

	c := &Command{
		Op:  "delete",
		Key: key,
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}

	f := s.raft.Apply(b, raftTimeout)
	return f.Error()
}

// Join joins a node, identified by nodeID and located at addr, to this store.
// The node must be ready to respond to Raft communications at that address.
func (s *Store) Join(nodeID, addr string) error {
	s.logger.Printf("received join request for remote node %s at %s", nodeID, addr)

	configFuture := s.raft.GetConfiguration()
	if err := configFuture.Error(); err != nil {
		s.logger.Printf("failed to get raft configuration: %v", err)
		return err
	}

	for _, srv := range configFuture.Configuration().Servers {
		// If a node already exists with either the joining node's ID or address,
		// that node may need to be removed from the config first.
		if srv.ID == raft.ServerID(nodeID) || srv.Address == raft.ServerAddress(addr) {
			// However if *both* the ID and the address are the same, then nothing -- not even
			// a join operation -- is needed.
			if srv.Address == raft.ServerAddress(addr) && srv.ID == raft.ServerID(nodeID) {
				s.logger.Printf("node %s at %s already member of cluster, ignoring join request", nodeID, addr)
				return nil
			}

			future := s.raft.RemoveServer(srv.ID, 0, 0)
			if err := future.Error(); err != nil {
				return fmt.Errorf("error removing existing node %s at %s: %s", nodeID, addr, err)
			}
		}
	}

	f := s.raft.AddVoter(raft.ServerID(nodeID), raft.ServerAddress(addr), 0, 0)
	if f.Error() != nil {
		return f.Error()
	}
	s.logger.Printf("node %s at %s joined successfully", nodeID, addr)
	return nil
}

func (s *Store) IsLeader() bool {
	return s.raft.State() == raft.Leader
}

// Status returns information about the Store.
func (s *Store) Status() (StoreStatus, error) {
	leaderServerAddr, leaderId := s.raft.LeaderWithID()
	leader := Node{
		ID:      string(leaderId),
		Address: string(leaderServerAddr),
	}

	servers := s.raft.GetConfiguration().Configuration().Servers
	followers := []Node{}
	me := Node{
		Address: s.opts.RaftBind,
	}
	for _, server := range servers {
		if server.ID != leaderId {
			followers = append(followers, Node{
				ID:      string(server.ID),
				Address: string(server.Address),
			})
		}

		if string(server.Address) == s.opts.RaftBind {
			me = Node{
				ID:      string(server.ID),
				Address: string(server.Address),
			}
		}
	}

	status := StoreStatus{
		Me:        me,
		Leader:    leader,
		Followers: followers,
	}

	return status, nil
}

func (s *Store) Apply(event *pb.Event) error {
	if err := s.raft.Apply(event.Data, raftTimeout).Error(); err != nil {
		return fmt.Errorf("failed to apply data (id: %s): %w", event.Id, err)
	}

	s.LastApplied = event.Index
	if err := s.persistLastApplied(); err != nil {
		s.logger.Printf("failed to persist last_applied: %v", err)
	}

	return nil
}

func (s *Store) lastAppliedPath() string {
	return fmt.Sprintf("%s/last_applied.json", s.opts.WalDir)
}

func (s *Store) persistLastApplied() error {
	path := s.lastAppliedPath()
	data, err := json.Marshal(map[string]uint64{"last_applied": s.LastApplied})
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func (s *Store) loadLastApplied() error {
	path := s.lastAppliedPath()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// Первый запуск — файла ещё нет, просто пропускаем без ошибки.
			s.logger.Printf("no last_applied file found, starting from index 0")
			s.LastApplied = 0
			return nil
		}
		return fmt.Errorf("failed to read last_applied file: %w", err)
	}

	var v map[string]uint64
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("failed to unmarshal last_applied file: %w", err)
	}

	s.LastApplied = v["last_applied"]
	s.logger.Printf("loaded last_applied index: %d", s.LastApplied)
	return nil
}
