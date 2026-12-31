// Package driver is the CSI driver: a controller that makes and plugs virtax disks, and a node half that mounts them.
package driver

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

// Name is the driver's name in a StorageClass.
const Name = "csi.virtax.dev"

// Version is set when the program is built.
var Version = "dev"

type identity struct {
	csi.UnimplementedIdentityServer
	controller bool
}

func (i identity) GetPluginInfo(context.Context, *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{Name: Name, VendorVersion: Version}, nil
}

func (i identity) Probe(context.Context, *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{}, nil
}

func (i identity) GetPluginCapabilities(context.Context, *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	answer := &csi.GetPluginCapabilitiesResponse{Capabilities: []*csi.PluginCapability{{
		Type: &csi.PluginCapability_VolumeExpansion_{VolumeExpansion: &csi.PluginCapability_VolumeExpansion{
			Type: csi.PluginCapability_VolumeExpansion_ONLINE,
		}},
	}}}
	if i.controller {
		answer.Capabilities = append(answer.Capabilities, &csi.PluginCapability{
			Type: &csi.PluginCapability_Service_{Service: &csi.PluginCapability_Service{
				Type: csi.PluginCapability_Service_CONTROLLER_SERVICE,
			}},
		}, &csi.PluginCapability{
			// For mirrored volumes, which are on two nodes. A plain one can be used on any.
			Type: &csi.PluginCapability_Service_{Service: &csi.PluginCapability_Service{
				Type: csi.PluginCapability_Service_VOLUME_ACCESSIBILITY_CONSTRAINTS,
			}},
		})
	}
	return answer, nil
}

func logged(ctx context.Context, request any, info *grpc.UnaryServerInfo, handle grpc.UnaryHandler) (any, error) {
	answer, err := handle(ctx, request)
	call := info.FullMethod[strings.LastIndex(info.FullMethod, "/")+1:]
	if err != nil {
		klog.Errorf("%s: %s: %s", call, status.Code(err), status.Convert(err).Message())
	} else {
		klog.V(2).Infof("%s: ok", call)
	}
	return answer, err
}

// Serve answers CSI calls on a socket until the context ends. Either half may be nil.
func Serve(ctx context.Context, endpoint string, controller *Controller, node *Node) error {
	path := strings.TrimPrefix(endpoint, "unix://")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(logged))
	csi.RegisterIdentityServer(server, identity{controller: controller != nil})
	if controller != nil {
		csi.RegisterControllerServer(server, controller)
	}
	if node != nil {
		csi.RegisterNodeServer(server, node)
	}
	stop := context.AfterFunc(ctx, server.GracefulStop)
	defer stop()
	klog.Infof("%s %s listens on %s", Name, Version, path)
	return server.Serve(listener)
}
