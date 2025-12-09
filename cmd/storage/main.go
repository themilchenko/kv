package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	replica "github.com/themilchenko/kv/internal/grpc"
	httpd "github.com/themilchenko/kv/internal/http"
	"github.com/themilchenko/kv/internal/provider"
	store "github.com/themilchenko/kv/internal/storage"
	pb "github.com/themilchenko/kv/proto"
	"google.golang.org/grpc"
)

// Command line defaults.
const (
	DefaultHTTPAddr = "localhost:11000"
	DefaultRaftAddr = "localhost:12000"
	DefaultGrpcAddr = "localhost:9090"
	defaultWalDir   = "wal"
)

// Command line parameters.
var (
	inmem         bool
	httpAddr      string
	raftAddr      string
	joinAddr      string
	nodeID        string
	grpcAddr      string
	followNodes   []string
	isActive      bool
	etcdEndpoints string
	clusterName   string
)

func init() {
	flag.BoolVar(&inmem, "inmem", false, "Use in-memory storage for Raft")
	flag.StringVar(&httpAddr, "haddr", DefaultHTTPAddr, "Set the HTTP bind address")
	flag.StringVar(&raftAddr, "raddr", DefaultRaftAddr, "Set Raft bind address")
	flag.StringVar(&grpcAddr, "gaddr", DefaultGrpcAddr, "Set Grpc bind address")
	flag.StringVar(&joinAddr, "join", "", "Set join address, if any")
	flag.StringVar(&nodeID, "id", "", "Node ID. If not set, same as Raft bind address")
	flag.BoolVar(&isActive, "active", false, "Set initial cluster state")
	flag.Func("follow-nodes", "Set grpc addresses to follow by", func(s string) error {
		nodes := slices.Collect(strings.SplitSeq(s, ","))
		for _, node := range nodes {
			if _, _, err := net.SplitHostPort(node); err != nil {
				return fmt.Errorf("failed to parse host:port sequence: %w", err)
			}
		}
		followNodes = nodes
		return nil
	})

	flag.StringVar(&etcdEndpoints, "etcd", "", "Comma-separated list of etcd endpoints (e.g. 127.0.0.1:2379)")
	flag.StringVar(&clusterName, "cluster-name", "cluster1", "Logical cluster name")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [options] <raft-data-path> \n", os.Args[0])
		flag.PrintDefaults()
	}
}

func main() {
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintf(os.Stderr, "No Raft storage directory specified\n")
		os.Exit(1)
	}

	if nodeID == "" {
		nodeID = raftAddr
	}

	// Ensure Raft storage exists.
	varDir := flag.Arg(0)
	if varDir == "" {
		log.Fatalln("No Raft storage directory specified")
	}
	if err := os.MkdirAll(varDir, 0o700); err != nil {
		log.Fatalf("failed to create path for Snap storage: %s", err.Error())
	}

	walDir := filepath.Join(varDir, defaultWalDir)
	if err := os.MkdirAll(walDir, 0o700); err != nil {
		log.Fatalf("failed to create path for WAL storage: %s", err.Error())
	}

	s := store.New(store.StoreOpts{
		ClusterAcitve: isActive,
		WalDir:        walDir,
		SnapDir:       varDir,
		RaftBind:      raftAddr,
	})
	if err := s.Open(joinAddr == "", nodeID); err != nil {
		log.Fatalf("failed to open store: %s", err.Error())
	}

	h := httpd.New(httpAddr, s)
	if err := h.Start(); err != nil {
		log.Fatalf("failed to start HTTP service: %s", err.Error())
	}

	// FIXME: check if var dir is already exists clearly.
	// _, err := os.Stat(varDir)
	// alreadeyJoined := err == nil

	// If join was specified, make the join request.
	if joinAddr != "" {
		if err := join(joinAddr, raftAddr, nodeID); err != nil {
			log.Fatalf("failed to join node at %s: %s", joinAddr, err.Error())
		}
	}

	// Register coordinator working with state provider.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		dcsClient *provider.EtcdDCS
		agent     *store.Agent
	)

	if etcdEndpoints != "" {
		endpoints := slices.Collect(strings.SplitSeq(etcdEndpoints, ","))
		d, err := provider.NewEtcdDCS(endpoints, "/xdrc")
		if err != nil {
			log.Fatalf("failed to create etcd DCS client: %s", err)
		}
		dcsClient = d

		role := provider.RolePassive
		if isActive {
			role = provider.RoleActive
		}

		agentCfg := store.AgentConfig{
			ClusterName:     clusterName,
			Role:            role,
			StatusTTL:       5 * time.Second,
			StatusInterval:  2 * time.Second,
			FailoverEnabled: true, // пока только публикация статуса
		}

		agent = store.NewAgent(s, dcsClient, agentCfg, log.Default())

		// координатор (агент) живёт только на лидере Raft-кластера
		go func() {
			var agentCancel context.CancelFunc

			for {
				select {
				case <-ctx.Done():
					if agentCancel != nil {
						agentCancel()
					}
					return

				case isLeader, ok := <-s.LeaderCh():
					if !ok {
						if agentCancel != nil {
							agentCancel()
						}
						return
					}

					if isLeader {
						if agentCancel != nil {
							agentCancel()
						}
						var leaderCtx context.Context
						leaderCtx, agentCancel = context.WithCancel(ctx)
						log.Println("[failover] node became Raft leader, starting agent")
						go agent.Run(leaderCtx)
					} else {
						if agentCancel != nil {
							log.Println("[failover] node lost Raft leadership, stopping agent")
							agentCancel()
							agentCancel = nil
						}
					}
				}
			}
		}()
	} else {
		log.Println("etcd endpoints not provided, failover agent disabled")
	}

	grpcServer := grpc.NewServer()
	repl := replica.NewReplica(s)
	pb.RegisterReplicaServer(grpcServer, repl)
	lis, err := net.Listen("tcp4", grpcAddr)
	if err != nil {
		log.Fatalf("failed to create listener for grpc server: %s", err)
	}

	go func() {
		log.Println("Serving grpc stream...")
		if err := grpcServer.Serve(lis); err != nil {
			log.Fatalf("failed to serve grpc server: %s", err)
		}
	}()

	rp, err := replica.NewReplicaPool(followNodes, s)
	if err != nil {
		log.Fatalf("failed to create replica pool: %s", err)
	}

	var clientCancel context.CancelFunc

	go func() {
		for clusterActive := range agent.LeaderCh() {
			if clusterActive {
				log.Println("Cluster is active")

				clientCancel()
			} else {
				log.Println("Cluster is passive")

				if !s.IsLeader() {
					continue
				}

				ctx, clientCancel = context.WithCancel(ctx)

				if s.LastApplied == 0 {
					log.Println("Starting to fetch snapshot...")
					if err := rp.FetchSnapshots(ctx); err != nil {
						log.Fatalf("failed to fetch snapshot: %s", err)
					}
				}

				log.Printf("Streaming events from %d...\n", s.LastApplied)
				if err := rp.StreamEvents(ctx, s.LastApplied); err != nil {
					log.Fatalf("failed to stream events: %s", err)
				}
			}
		}
	}()

	// Register grpc service.
	// if isActive {
	// 	log.Println("Cluster is active")
	//
	// 	grpcServer := grpc.NewServer()
	// 	repl := replica.NewReplica(s)
	// 	pb.RegisterReplicaServer(grpcServer, repl)
	// 	lis, err := net.Listen("tcp4", grpcAddr)
	// 	if err != nil {
	// 		log.Fatalf("failed to create listener for grpc server: %s", err)
	// 	}
	//
	// 	go func() {
	// 		log.Println("Serving grpc stream...")
	// 		if err := grpcServer.Serve(lis); err != nil {
	// 			log.Fatalf("failed to serve grpc server: %s", err)
	// 		}
	// 	}()
	// } else {
	// 	log.Println("Cluster is passive")
	//
	// 	rp, err := replica.NewReplicaPool(followNodes, s)
	// 	if err != nil {
	// 		log.Fatalf("failed to create replica pool: %s", err)
	// 	}
	//
	// 	ctx, cancel := context.WithCancel(context.Background())
	// 	defer cancel()
	//
	// 	// if joinAddr == "" {
	// 	// 	if s.LastApplied == 0 {
	// 	// 		log.Println("Starting to fetch snapshot...")
	// 	// 		if err := rp.FetchSnapshots(ctx); err != nil {
	// 	// 			log.Fatalf("failed to fetch snapshot: %s", err)
	// 	// 		}
	// 	// 	}
	// 	//
	// 	// 	log.Printf("Streaming events from %d...\n", s.LastApplied)
	// 	// 	if err := rp.StreamEvents(ctx, s.LastApplied); err != nil {
	// 	// 		log.Fatalf("failed to stream events: %s", err)
	// 	// 	}
	// 	// }
	// 	for isLeader := range s.LeaderCh() {
	// 		if !isLeader {
	// 			continue
	// 		}
	//
	// 		if s.LastApplied == 0 {
	// 			log.Println("Starting to fetch snapshot...")
	// 			if err := rp.FetchSnapshots(ctx); err != nil {
	// 				log.Fatalf("failed to fetch snapshot: %s", err)
	// 			}
	// 		}
	//
	// 		log.Printf("Streaming events from %d...\n", s.LastApplied)
	// 		if err := rp.StreamEvents(ctx, s.LastApplied); err != nil {
	// 			log.Fatalf("failed to stream events: %s", err)
	// 		}
	// 	}
	// }

	// We're up and running!
	log.Printf("hraftd started successfully, listening on http://%s", httpAddr)

	terminate := make(chan os.Signal, 1)
	signal.Notify(terminate, os.Interrupt)
	<-terminate
	log.Println("hraftd exiting")
}

func join(joinAddr, raftAddr, nodeID string) error {
	b, err := json.Marshal(map[string]string{"addr": raftAddr, "id": nodeID})
	if err != nil {
		return err
	}
	resp, err := http.Post(fmt.Sprintf("http://%s/join", joinAddr), "application-type/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}
