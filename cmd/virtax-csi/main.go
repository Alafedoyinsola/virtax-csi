// Command virtax-csi is the CSI driver for virtax: its controller, its node half, and the broker that holds the key.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/Alafedoyinsola/virtax-csi/internal/broker"
	"github.com/Alafedoyinsola/virtax-csi/internal/driver"
	"github.com/Alafedoyinsola/virtax-csi/internal/failover"
	"github.com/Alafedoyinsola/virtax-csi/internal/host"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/cluster"
	"github.com/Alafedoyinsola/virtax-csi/internal/virtax"
)

const usage = `usage: virtax-csi controller|node|all|broker [flags]

controller, node and all (both in one) answer CSI calls on --endpoint.
broker runs as a virtax host service, which gives it --listen, --config and --worker.`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err := run(ctx, os.Args[1], os.Args[2:]); err != nil {
		klog.ErrorS(err, "virtax-csi ends")
		klog.Flush()
		os.Exit(1)
	}
}

func run(ctx context.Context, part string, args []string) error {
	flags := flag.NewFlagSet(part, flag.ExitOnError)
	klog.InitFlags(flags)
	if part == "broker" {
		return runBroker(ctx, flags, args)
	}
	if part != "controller" && part != "node" && part != "all" {
		return errors.New(usage)
	}
	endpoint := flags.String("endpoint", "unix:///csi/csi.sock", "the socket to answer CSI calls on")
	name := flags.String("cluster", "", "the name of this Kubernetes cluster, which the broker knows it by")
	node := flags.String("node-id", os.Getenv("NODE_NAME"), "the id of this node's machine, or its name when no other machine has it")
	// A machine of virtax 0.1.21 with one net shows 26 disks besides the one it boots from. It takes one less for each
	// further device.
	most := flags.Int("max-volumes", 24, "the volumes one node takes")
	after := flags.Duration("failover-after", 0, "how long a node's machine has to be stopped before its pods are moved to other nodes; 0 leaves them")
	if err := flags.Parse(args); err != nil {
		return err
	}
	var controller *driver.Controller
	var half *driver.Node
	if part != "node" {
		if *name == "" {
			return errors.New("--cluster is needed")
		}
		api, err := virtax.Dial(os.Getenv("VIRTAX_API"), os.Getenv("VIRTAX_API_KEY"))
		if err != nil {
			return err
		}
		defer api.Close()
		controller = &driver.Controller{API: api, Cluster: *name, Most: *most}
	}
	if controller != nil && *after > 0 {
		config, err := rest.InClusterConfig()
		if err != nil {
			return err
		}
		kube, err := kubernetes.NewForConfig(config)
		if err != nil {
			return err
		}
		go failover.Lead(ctx, kube, os.Getenv("POD_NAMESPACE"), os.Getenv("POD_NAME"), &failover.Watcher{
			Kube: kube, Volumes: controller, Driver: driver.Name, After: *after, Every: time.Second, Now: time.Now,
		})
	}
	if part != "controller" {
		if *node == "" {
			return errors.New("--node-id or NODE_NAME is needed")
		}
		half = &driver.Node{ID: *node, Most: *most, Machine: host.New(), Waits: 20 * time.Second}
	}
	return driver.Serve(ctx, *endpoint, controller, half)
}

// runBroker reads its config, which names for each Kubernetes cluster the variable that has its token:
// {"clusters": {"prod": "TOKEN_PROD"}}. virtax fills variables from a secret store.
func runBroker(ctx context.Context, flags *flag.FlagSet, args []string) error {
	listen := flags.String("listen", "", "the address to listen on")
	config := flags.String("config", "", "the file with the config")
	worker := flags.String("worker", "", "the socket the worker answers on")
	port := flags.String("port", "7400", "the port to listen on")
	if err := flags.Parse(args); err != nil {
		return err
	}
	text, err := os.ReadFile(*config)
	if err != nil {
		return err
	}
	var given struct {
		Clusters map[string]string `json:"clusters"`
	}
	if err := json.Unmarshal(text, &given); err != nil {
		return fmt.Errorf("the config: %w", err)
	}
	if len(given.Clusters) == 0 {
		return errors.New("the config names no clusters")
	}
	tokens := map[string]string{}
	for name, variable := range given.Clusters {
		if tokens[name] = os.Getenv(variable); tokens[name] == "" {
			return fmt.Errorf("the variable %s, for the token of the cluster %s, is not set", variable, name)
		}
	}
	api, err := virtax.Dial(os.Getenv("VIRTAX_API"), os.Getenv("VIRTAX_API_KEY"))
	if err != nil {
		return err
	}
	defer api.Close()
	conn, err := grpc.NewClient("unix://"+*worker, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	listener, err := net.Listen("tcp", net.JoinHostPort(*listen, *port))
	if err != nil {
		return err
	}
	server := (&broker.Broker{API: api, Worker: cluster.NewHostedClient(conn), Tokens: tokens}).Server()
	defer context.AfterFunc(ctx, server.GracefulStop)()
	klog.Infof("the broker %s listens on %s for %d clusters", driver.Version, listener.Addr(), len(tokens))
	return server.Serve(listener)
}
