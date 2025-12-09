package replica

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/themilchenko/kv/internal/storage"
)

const defaultRetriesCount = 5

// ReplicaPool управляет множеством ReplicaClient и выбирает активный по round-robin
type ReplicaPool struct {
	mu         sync.Mutex
	clients    []*ReplicaClient
	next       int
	retry      int
	maxRetries int
}

// NewReplicaPool создаёт пул клиентов по списку эндпоинтов
func NewReplicaPool(addrs []string, store *storage.Store) (*ReplicaPool, error) {
	pool := &ReplicaPool{
		maxRetries: len(addrs) * defaultRetriesCount,
	}

	for _, addr := range addrs {
		client, err := NewReplicaClient(addr, store)
		if err != nil {
			log.Printf("[replica-pool] skip %s: %v", addr, err)
			continue
		}
		pool.clients = append(pool.clients, client)
	}

	if len(pool.clients) == 0 {
		return nil, fmt.Errorf("no valid replica clients initialized")
	}

	return pool, nil
}

// Close закрывает все соединения
func (p *ReplicaPool) Close() {
	for _, c := range p.clients {
		_ = c.Close()
	}
}

// nextClient возвращает клиента по round-robin
func (p *ReplicaPool) nextClient() *ReplicaClient {
	p.mu.Lock()
	defer p.mu.Unlock()

	c := p.clients[p.next]
	p.next = (p.next + 1) % len(p.clients)
	return c
}

// FetchSnapshots пытается получить снапшоты с активного мастера
func (p *ReplicaPool) FetchSnapshots(ctx context.Context) error {
	for p.retry < p.maxRetries {
		client := p.nextClient()
		err := client.FetchSnapshots(ctx)
		if err == nil {
			p.retry = 0
			return nil
		}
		if isNotMaster(err) {
			log.Printf("[replica-pool] %s not master, trying next...", client.conn.Target())
			continue
		}
		p.retry++
		log.Printf("[replica-pool] fetch snapshots from %s failed: %v", client.conn.Target(), err)
	}
	return fmt.Errorf("no master node available for snapshots")
}

// StreamEvents подключается к мастеру и слушает его события
func (p *ReplicaPool) StreamEvents(ctx context.Context, lastCommitted uint64) error {
	for p.retry < p.maxRetries {
		client := p.nextClient()
		log.Println("[replica-pool] trying", client.conn.Target())
		err := client.StreamEvents(ctx, lastCommitted)
		if err == nil {
			p.retry = 0
			return nil
		}
		if isNotMaster(err) {
			log.Printf("[replica-pool] %s not master, switching...", client.conn.Target())
			continue
		}
		p.retry++
		log.Printf("[replica-pool] stream from %s failed: %v", client.conn.Target(), err)
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("no master node available for event stream")
}

func isNotMaster(err error) bool {
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.FailedPrecondition
}
