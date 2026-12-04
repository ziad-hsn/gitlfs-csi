package csi

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// driverNamePattern is the CSI rule for a plugin name: at most 63 characters, alphanumeric at
// both ends, with dashes, dots and alphanumerics between.
var driverNamePattern = regexp.MustCompile(`^[a-zA-Z0-9]([-a-zA-Z0-9.]{0,61}[a-zA-Z0-9])?$`)

// Identity is the CSI Identity service.
type Identity struct {
	csipb.UnimplementedIdentityServer
	name    string
	version string
	store   Writable
}

// Writable is the part of the store of volumes that tells whether the driver can work.
type Writable interface {
	CheckWritable() error
}

// NewIdentity returns the Identity service of a driver with the given name and version.
func NewIdentity(name, version string, s Writable) (*Identity, error) {
	if !driverNamePattern.MatchString(name) {
		return nil, fmt.Errorf("driver name %q is not a valid CSI plugin name", name)
	}
	if version == "" {
		return nil, errors.New("driver version is empty")
	}
	return &Identity{name: name, version: version, store: s}, nil
}

// GetPluginInfo returns the driver's name and version.
func (s *Identity) GetPluginInfo(context.Context, *csipb.GetPluginInfoRequest) (*csipb.GetPluginInfoResponse, error) {
	return &csipb.GetPluginInfoResponse{Name: s.name, VendorVersion: s.version}, nil
}

// GetPluginCapabilities returns no capabilities: the driver has no controller service, and its
// volumes are available on every node.
func (s *Identity) GetPluginCapabilities(context.Context, *csipb.GetPluginCapabilitiesRequest) (*csipb.GetPluginCapabilitiesResponse, error) {
	return &csipb.GetPluginCapabilitiesResponse{}, nil
}

// Probe reports the driver ready when its store can be written to.
func (s *Identity) Probe(context.Context, *csipb.ProbeRequest) (*csipb.ProbeResponse, error) {
	if err := s.store.CheckWritable(); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	return &csipb.ProbeResponse{Ready: wrapperspb.Bool(true)}, nil
}
