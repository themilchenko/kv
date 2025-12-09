package replica

import (
	"bytes"
	"fmt"
	"io"
	"time"

	"github.com/hashicorp/raft"
	"github.com/themilchenko/kv/internal/storage"
	pb "github.com/themilchenko/kv/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

var ErrNotMaster error = status.Errorf(codes.FailedPrecondition, "current node isn't master")

type Replica struct {
	pb.UnimplementedReplicaServer
	store *storage.Store
}

func NewReplica(s *storage.Store) *Replica {
	return &Replica{store: s}
}

func (r *Replica) GetSnapshots(_ *emptypb.Empty, server grpc.ServerStreamingServer[pb.Event]) error {
	if !r.store.IsLeader() {
		return ErrNotMaster
	}

	snaps, err := r.store.Snapshots.List()
	if err != nil {
		return fmt.Errorf("list snapshots: %w", err)
	}

	for _, meta := range snaps {
		_, snap, err := r.store.Snapshots.Open(meta.ID)
		if err != nil {
			return fmt.Errorf("failed to open snapshot %s: %w", meta.ID, err)
		}

		var buf bytes.Buffer
		if _, err := io.Copy(&buf, snap); err != nil {
			return fmt.Errorf("failed to read snapshot %s: %w", meta.ID, err)
		}

		event := &pb.Event{
			Data: buf.Bytes(),
			Id:   meta.ID,
		}

		if err := server.Send(event); err != nil {
			return fmt.Errorf("failed to send snapshot %s: %w", meta.ID, err)
		}
	}

	return nil
}

func (r *Replica) GetEvents(state *pb.State, stream pb.Replica_GetEventsServer) error {
	lastIndex := state.LastAppliedIndex

	for {
		if !r.store.IsLeader() {
			return ErrNotMaster
		}

		// Get the latest commited index from WAL.
		latestIndex, err := r.store.Wal.LastIndex()
		if err != nil {
			return fmt.Errorf("failed to get last index: %w", err)
		}

		// If there is no new events, wait for it.
		if latestIndex <= lastIndex {
			select {
			case <-stream.Context().Done():
				return stream.Context().Err()
			case <-time.After(500 * time.Millisecond):
				continue
			}
		}

		// Читаем новые логи по порядку
		for i := lastIndex + 1; i <= latestIndex; i++ {
			var entry raft.Log
			if err := r.store.Wal.GetLog(i, &entry); err != nil {
				return fmt.Errorf("get log %d: %w", i, err)
			}

			// Send only dml events.
			if entry.Type == raft.LogCommand {
				if err := stream.Send(&pb.Event{
					Id:   fmt.Sprintf("%d", entry.Index),
					Data: entry.Data,
				}); err != nil {
					return err
				}
			}

			lastIndex = i
		}
	}
}
