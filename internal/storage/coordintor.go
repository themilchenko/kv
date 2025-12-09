package storage

import (
	"context"
	"log"
	"time"

	"github.com/themilchenko/kv/internal/provider"
)

// AgentConfig описывает настройки агента.
type AgentConfig struct {
	ClusterName     string
	Role            provider.ClusterRole
	StatusTTL       time.Duration // TTL ключа статуса в etcd
	StatusInterval  time.Duration // как часто публиковать статус
	FailoverEnabled bool          // включён ли автоматический фейловер
}

// Agent отвечает за публикацию статуса и (в будущем) за фейловер.
type Agent struct {
	store *Store
	dcs   *provider.EtcdDCS
	cfg   AgentConfig

	leaderCh chan bool

	logger *log.Logger
}

func NewAgent(store *Store, dcsClient *provider.EtcdDCS, cfg AgentConfig, logger *log.Logger) *Agent {
	if logger == nil {
		logger = log.Default()
	}
	return &Agent{
		leaderCh: make(chan bool, 1),
		store:    store,
		dcs:      dcsClient,
		cfg:      cfg,
		logger:   logger,
	}
}

func (a *Agent) LeaderCh() <-chan bool {
	return a.leaderCh
}

func (a *Agent) Run(ctx context.Context) {
	ticker := time.NewTicker(a.cfg.StatusInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			a.logger.Println("[failover] agent stopped")
			return
		case <-ticker.C:
			a.publishStatus(ctx)

			if a.cfg.FailoverEnabled {
				a.handleActiveLock(ctx)
			}
		}
	}
}

func (a *Agent) publishStatus(ctx context.Context) {
	status, err := a.store.Status()
	if err != nil {
		a.logger.Printf("[failover] failed to get store status: %v", err)
		return
	}

	role := provider.RolePassive
	if a.store.IsClusterActive() {
		role = provider.RoleActive
	}

	st := provider.ClusterStatus{
		ClusterName:    a.cfg.ClusterName,
		Role:           role,
		LeaderID:       status.Leader.ID,
		LastAppliedLSN: a.store.LastAppliedIndex(),
		Epoch:          a.store.raft.CurrentTerm(),
		UpdatedAt:      time.Now().UTC(),
	}

	if err := a.dcs.PublishStatus(ctx, st, a.cfg.StatusTTL); err != nil {
		a.logger.Printf("[failover] failed to publish status: %v", err)
		return
	}

	a.logger.Printf("[failover] published status: role=%s leader=%s last_lsn=%d",
		st.Role, st.LeaderID, st.LastAppliedLSN)
}

func (a *Agent) handleActiveLock(ctx context.Context) {
	if a.cfg.InitialStatus == provider.RolePassive {
		// Make active cluster status to lock its status firstly.
		_, ok, err := a.dcs.GetActiveCluster(ctx)
		if !ok && err != nil {
			a.logger.Printf("[failover] GetActiveCluster error: %v", err)
			return
		}
	}

	// Пытаемся захватить active_lock.
	acquired, err := a.dcs.TryAcquireActive(ctx, a.cfg.ClusterName, a.cfg.StatusTTL)
	if err != nil {
		a.logger.Printf("[failover] TryAcquireActive error: %v", err)
		return
	}

	if acquired {
		// Мы успешно захватили lock — этот кластер теперь активный.
		if a.store.SetClusterActive(true) {
			a.leaderCh <- true
		}
		a.logger.Printf("[failover] cluster %s acquired active_lock", a.cfg.ClusterName)
		return
	}

	// Не захватили — смотрим, кто сейчас считается активным.
	activeName, ok, err := a.dcs.GetActiveCluster(ctx)
	if err != nil {
		a.logger.Printf("[failover] GetActiveCluster error: %v", err)
		return
	}

	if ok && activeName == a.cfg.ClusterName {
		// Уже записаны как активный в etcd (например, обновление lease).
		if a.store.SetClusterActive(true) {
			a.leaderCh <- true
		}
	} else {
		// Активный — кто-то другой (или никого).
		if a.store.SetClusterActive(false) {
			a.leaderCh <- false
		}
	}
}
