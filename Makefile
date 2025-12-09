build_node:
	go build -o ./bin/node ./cmd/storage/main.go

build_clusterctl:
	go build -o ./bin/clusterctl ./cmd/clusterctl/main.go

build: build_node build_clusterctl

proto:
	protoc --go_out=. --go_opt=paths=source_relative --go-grpc_out=. \
		--go-grpc_opt=paths=source_relative ./proto/replica.proto
