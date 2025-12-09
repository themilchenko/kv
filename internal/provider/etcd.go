package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// ClusterRole описывает роль кластера с точки зрения failover.
type ClusterRole string

const (
	RoleActive  ClusterRole = "active"
	RolePassive ClusterRole = "passive"
)

// ClusterStatus — агрегированный статус кластера, который мы будем хранить в etcd.
type ClusterStatus struct {
	ClusterName    string      `json:"cluster_name"`
	Role           ClusterRole `json:"role"`
	LeaderID       string      `json:"leader_id"`
	LastAppliedLSN uint64      `json:"last_applied_lsn"`
	Epoch          uint64      `json:"epoch"`
	UpdatedAt      time.Time   `json:"updated_at"`
}

// EtcdDCS — обёртка над etcd.
type EtcdDCS struct {
	cli    *clientv3.Client
	prefix string
}

// NewEtcdDCS создаёт клиент etcd.
func NewEtcdDCS(endpoints []string, prefix string) (*EtcdDCS, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no etcd endpoints provided")
	}

	cli, err := clientv3.New(clientv3.Config{
		Endpoints:   endpoints,
		DialTimeout: 5 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create etcd client: %w", err)
	}

	return &EtcdDCS{
		cli:    cli,
		prefix: prefix,
	}, nil
}

func (d *EtcdDCS) Close() error {
	return d.cli.Close()
}

func (d *EtcdDCS) statusKey(clusterName string) string {
	return fmt.Sprintf("%s/clusters/%s/status", d.prefix, clusterName)
}

func (d *EtcdDCS) activeLockKey() string {
	return fmt.Sprintf("%s/active_lock", d.prefix)
}

// PublishStatus пишет/обновляет статус кластера с TTL.
func (d *EtcdDCS) PublishStatus(ctx context.Context, st ClusterStatus, ttl time.Duration) error {
	data, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("marshal status: %w", err)
	}

	// Создаём lease с заданным TTL.
	lease, err := d.cli.Grant(ctx, int64(ttl.Seconds()))
	if err != nil {
		return fmt.Errorf("grant lease: %w", err)
	}

	_, err = d.cli.Put(ctx, d.statusKey(st.ClusterName), string(data), clientv3.WithLease(lease.ID))
	if err != nil {
		return fmt.Errorf("put status: %w", err)
	}

	return nil
}

// GetStatus читает статус кластера из etcd.
func (d *EtcdDCS) GetStatus(ctx context.Context, clusterName string) (ClusterStatus, bool, error) {
	resp, err := d.cli.Get(ctx, d.statusKey(clusterName))
	if err != nil {
		return ClusterStatus{}, false, fmt.Errorf("get status: %w", err)
	}
	if len(resp.Kvs) == 0 {
		return ClusterStatus{}, false, nil
	}

	var st ClusterStatus
	if err := json.Unmarshal(resp.Kvs[0].Value, &st); err != nil {
		return ClusterStatus{}, false, fmt.Errorf("unmarshal status: %w", err)
	}

	return st, true, nil
}

// TryAcquireActive пытается атомарно захватить роль active для данного кластера.
// Простейшая версия: если ключ active_lock не существует — создать его.
func (d *EtcdDCS) TryAcquireActive(ctx context.Context, clusterName string, ttl time.Duration) (bool, error) {
	lease, err := d.cli.Grant(ctx, int64(ttl.Seconds()))
	if err != nil {
		return false, fmt.Errorf("grant lease: %w", err)
	}

	val := []byte(clusterName)

	txn := d.cli.Txn(ctx).
		If(clientv3.Compare(clientv3.Version(d.activeLockKey()), "=", 0)).
		Then(clientv3.OpPut(d.activeLockKey(), string(val), clientv3.WithLease(lease.ID)))

	resp, err := txn.Commit()
	if err != nil {
		return false, fmt.Errorf("txn commit: %w", err)
	}

	return resp.Succeeded, nil
}

// GetActiveCluster возвращает имя кластера, который сейчас помечен active.
func (d *EtcdDCS) GetActiveCluster(ctx context.Context) (string, bool, error) {
	resp, err := d.cli.Get(ctx, d.activeLockKey())
	if err != nil {
		return "", false, fmt.Errorf("get active_lock: %w", err)
	}
	if len(resp.Kvs) == 0 {
		return "", false, nil
	}
	return string(resp.Kvs[0].Value), true, nil
}
