// Package virtax is the part of virtax's control API that a CSI driver needs.
package virtax

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/Alafedoyinsola/virtax-csi/internal/pb/control/disk"
	controlmachine "github.com/Alafedoyinsola/virtax-csi/internal/pb/control/machine"
)

// LabelCluster names the Kubernetes cluster a disk or a machine belongs to. The broker goes by it.
const LabelCluster = "csi.virtax.dev/cluster"

// Client calls one virtax cluster.
type Client struct {
	Disks    disk.DiskClient
	Machines controlmachine.MachineClient
	conn     *grpc.ClientConn
}

type bearer string

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(b)}, nil
}

// RequireTransportSecurity is false because virtax serves its private network without TLS.
func (bearer) RequireTransportSecurity() bool { return false }

// Dial takes the address in the forms vx takes it: https://api.example.com, or the address of a control node.
func Dial(api, key string) (*Client, error) {
	target, transport, err := target(api)
	if err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(transport), grpc.WithPerRPCCredentials(bearer(key)))
	if err != nil {
		return nil, fmt.Errorf("virtax at %s: %w", api, err)
	}
	return &Client{Disks: disk.NewDiskClient(conn), Machines: controlmachine.NewMachineClient(conn), conn: conn}, nil
}

func target(api string) (string, credentials.TransportCredentials, error) {
	if api == "" {
		return "", nil, errors.New("no address of virtax's API is given")
	}
	if name, ok := strings.CutPrefix(api, "https://"); ok {
		return withPort(strings.TrimSuffix(name, "/"), "443"), credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12}), nil
	}
	return withPort(api, "7400"), insecure.NewCredentials(), nil
}

func withPort(address, port string) string {
	if _, _, err := net.SplitHostPort(address); err == nil {
		return address
	}
	return net.JoinHostPort(strings.Trim(address, "[]"), port)
}

// Close ends the connection.
func (c *Client) Close() error { return c.conn.Close() }

// The failures the driver acts on, by the names virtax gives them in a refusal's details.
const (
	DiskNotLetGo   = "virtax.machine.DiskNotLetGo"
	NotReady       = "virtax.machine.NotReady"
	NameInUse      = "virtax.machine.NameInUse"
	DiskInUse      = "virtax.machine.DiskInUse"
	NoSuchDevice   = "virtax.machine.NoSuchDevice"
	NoLeader       = "virtax.cluster.NoLeader"
	OutcomeUnknown = "virtax.cluster.OutcomeUnknown"
)

// Is reports whether virtax refused with one of these failures. They are told by name, so that a failure this
// program has no type for is still told apart.
func Is(err error, failures ...string) bool {
	for _, detail := range status.Convert(err).Proto().GetDetails() {
		if slices.Contains(failures, detail.GetTypeUrl()[strings.LastIndex(detail.GetTypeUrl(), "/")+1:]) {
			return true
		}
	}
	return false
}

// Missing reports whether what the call named does not exist.
func Missing(err error) bool { return status.Code(err) == codes.NotFound }

// Passes reports whether virtax refused for a reason that goes away by itself, with nothing changed.
func Passes(err error) bool {
	return Is(err, DiskNotLetGo, NotReady, NoLeader)
}

// Again repeats a call while its refusal is one that passes, until the context ends.
func Again[T any](ctx context.Context, call func() (T, error)) (T, error) {
	wait := 50 * time.Millisecond
	for {
		answer, err := call()
		if err == nil || !Passes(err) {
			return answer, err
		}
		select {
		case <-ctx.Done():
			return answer, err
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Second)
	}
}
