package config

type ClusterStatus string

const (
	Active  ClusterStatus = "active"
	Passive ClusterStatus = "passive"
)

type Config struct {
	ClusterStatus ClusterStatus `mapstructure:"cluster_status"`
	FollowList    []string      `mapstructure:"follow_list"`
	Cluster       []*Node       `mapstructure:"cluster"`
	DataDir       string        `mapstructure:"data_dir"`
	Leader        string        `mapstructure:"leader"`
	BinPath       string        `mapstructure:"bin_path"`
	ClusterName   string        `mapstructure:"cluster_name"`
	Etcd          string        `mapstructure:"etcd"`
}

type Node struct {
	Alias       string `mapstructure:"alias"`
	HttpAddress string `mapstructure:"http_address"`
	RpcAddress  string `mapstructure:"rpc_address"`
	GrpcAddress string `mapstructure:"grpc_address"`
	FollowList  []string
}
