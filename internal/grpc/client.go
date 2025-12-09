package replica

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"

	"github.com/themilchenko/kv/internal/storage"
	pb "github.com/themilchenko/kv/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/emptypb"
)

// ReplicaClient оборачивает логику репликации с удалённого кластера
type ReplicaClient struct {
	conn   *grpc.ClientConn
	client pb.ReplicaClient
	store  *storage.Store
}

// NewReplicaClient создает новый клиент репликации
func NewReplicaClient(addr string, store *storage.Store) (*ReplicaClient, error) {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("dial source cluster: %w", err)
	}

	client := pb.NewReplicaClient(conn)
	return &ReplicaClient{
		conn:   conn,
		client: client,
		store:  store,
	}, nil
}

func (rc *ReplicaClient) Close() error {
	return rc.conn.Close()
}

func (rc *ReplicaClient) FetchSnapshots(ctx context.Context) error {
	stream, err := rc.client.GetSnapshots(ctx, &emptypb.Empty{})
	if err != nil {
		return fmt.Errorf("get snapshots stream: %w", err)
	}

	for {
		if !rc.store.IsLeader() {
			return errors.New("current node is not a leader")
		}
		event, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("receive snapshot: %w", err)
		}

		log.Printf("[replica] received snapshot %s (%d bytes)", event.Id, len(event.Data))

		if err := rc.store.Apply(event); err != nil {
			return fmt.Errorf("failed to apply data (id: %s): %w", event.Id, err)
		}
	}

	return nil
}

func (rc *ReplicaClient) StreamEvents(ctx context.Context, lastCommitted uint64) error {
	stream, err := rc.client.GetEvents(ctx, &pb.State{LastAppliedIndex: lastCommitted})
	if err != nil {
		return fmt.Errorf("get events stream: %w", err)
	}

	for {
		if !rc.store.IsLeader() {
			return errors.New("current node is not a leader")
		}

		event, err := stream.Recv()
		if err == io.EOF {
			log.Println("[replica] stream ended")
			return nil
		}
		if err != nil {
			return fmt.Errorf("receive event: %w", err)
		}

		log.Printf("[replica] event %s (%d bytes)", event.Id, len(event.Data))

		if err := rc.store.Apply(event); err != nil {
			return fmt.Errorf("failed to apply data (id: %s): %w", event.Id, err)
		}
	}
}
