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
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/Alafedoyinsola/virtax-csi/internal/broker"
	"github.com/Alafedoyinsola/virtax-csi/internal/driver"
	"github.com/Alafedoyinsola/virtax-csi/internal/failover"
	"github.com/Alafedoyinsola/virtax-csi/internal/host"
	"github.com/Alafedoyinsola/virtax-csi/internal/mirror"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/cluster"
	"github.com/Alafedoyinsola/virtax-csi/internal/virtax"
)

const usage = `usage: virtax-csi controller|node|all|broker [flags]

controller, node and all (both in one) answer CSI calls on --endpoint.
broker runs as a virtax host service, which gives it --listen, --config and --worker.
Under the name "fence" it is what a node's kernel asks about mirrored volumes.`

func main() {
	if filepath.Base(os.Args[0]) == mirror.Helper {
		os.Exit(mirror.Help(filepath.Dir(os.Args[0]), os.Args[1:], 10*time.Minute))
	}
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
	silent := flags.Duration("mirror-after", 0, "the controller: how long a node has to say nothing before its mirrored volumes go on at the other node; 0 is no mirrored volumes")
	address := flags.String("mirror-address", "", "the node: its own address, for mirrored volumes; without one it keeps no halves")
	shared := flags.String("mirror-directory", "/var/lib/kubelet/plugins/csi.virtax.dev", "the node: where the directory of --endpoint is outside of this container")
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
	if controller != nil && (*after > 0 || *silent > 0) {
		kube, mirrors, err := inCluster()
		if err != nil {
			return err
		}
		var watchers []func(context.Context)
		if *after > 0 {
			watchers = append(watchers, (&failover.Watcher{
				Kube: kube, Volumes: controller, Driver: driver.Name, After: *after, Every: time.Second, Now: time.Now,
			}).Run)
		}
		if *silent > 0 {
			controller.Mirrors = mirrors
			controller.Able = func(ctx context.Context) ([]string, error) {
				return mirror.Able(ctx, kube, driver.Name, driver.TopologyMirrors)
			}
			watchers = append(watchers, (&mirror.Takeover{
				Kube: kube, Store: mirrors, Driver: driver.Name, After: *silent, Every: time.Second, Now: time.Now,
			}).Run)
		}
		go failover.Lead(ctx, kube, os.Getenv("POD_NAMESPACE"), os.Getenv("POD_NAME"), watchers...)
	}
	if part != "controller" {
		if *node == "" {
			return errors.New("--node-id or NODE_NAME is needed")
		}
		machine := host.New()
		half = &driver.Node{ID: *node, Most: *most, Machine: machine, Waits: 20 * time.Second}
		if _, err := os.Stat("/proc/drbd"); err != nil || *address == "" {
			klog.Infof("this node keeps no halves of mirrored volumes: DRBD loaded: %t, address: %q", err == nil, *address)
		} else {
			agent, err := keep(ctx, machine, *node, *address, filepath.Dir(strings.TrimPrefix(*endpoint, "unix://")), *shared)
			if err != nil {
				return fmt.Errorf("mirrored volumes: %w", err)
			}
			half.Mirrors = agent
		}
	}
	return driver.Serve(ctx, *endpoint, controller, half)
}

// inCluster gives the ways to Kubernetes. A call that hangs is given up soon: when the network comes back, whoever was
// cut off has to notice.
func inCluster() (kubernetes.Interface, mirror.Store, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, nil, err
	}
	config.Timeout, config.QPS, config.Burst = 10*time.Second, 50, 100
	kube, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, nil, err
	}
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, nil, err
	}
	return kube, mirror.Kube{Client: client}, nil
}

// keep starts what looks after this node's halves of mirrored volumes.
func keep(ctx context.Context, machine *host.Host, node, address, directory, onNode string) (*mirror.Agent, error) {
	_, mirrors, err := inCluster()
	if err != nil {
		return nil, err
	}
	agent := &mirror.Agent{
		Node: node, Address: address, Store: mirrors, Every: time.Second,
		Kernel: &mirror.Drive{Files: "/run/virtax-csi", Node: node},
		Device: func(ctx context.Context, disk string) (string, error) {
			ctx, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			defer stop()
			return machine.Device(ctx, driver.Serial(disk))
		},
	}
	if err := mirror.Install(directory, onNode); err != nil {
		return nil, err
	}
	go func() {
		for ctx.Err() == nil {
			if err := agent.Answer(ctx, directory); err != nil {
				klog.Errorf("answering the kernel: %v", err)
				time.Sleep(time.Second)
			}
		}
	}()
	go agent.Run(ctx)
	return agent, nil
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
