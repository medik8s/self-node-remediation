package peerhealth

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/go-logr/logr"
	"github.com/medik8s/common/pkg/boundary"
	"google.golang.org/grpc"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	selfNodeRemediationApis "github.com/medik8s/self-node-remediation/v5/api"
	"github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
	"github.com/medik8s/self-node-remediation/v5/internal/certificates"
	"github.com/medik8s/self-node-remediation/v5/internal/controller"
)

const (
	connectionTimeout = 5 * time.Second
)

var (
	snrRes = schema.GroupVersionResource{
		Group:    v1alpha1.GroupVersion.Group,
		Version:  v1alpha1.GroupVersion.Version,
		Resource: "selfnoderemediations",
	}
	nodeRes = schema.GroupVersionResource{
		Group:    corev1.SchemeGroupVersion.Group,
		Version:  corev1.SchemeGroupVersion.Version,
		Resource: "nodes",
	}
)

type Server struct {
	UnimplementedPeerHealthServer
	c                client.Client
	reader           client.Reader
	log              logr.Logger
	certReader       certificates.CertStorageReader
	port             int
	apiServerTimeout time.Duration
	// trust enforces the trusted-namespace boundary (CVE-2026-133354) at the
	// health-check serving path: a SelfNodeRemediation CR created outside the
	// trusted namespaces must never make this server report its node as
	// unhealthy, regardless of whether the controller also ignores it. The
	// peer-health server is a separate decision path from the reconcile loop
	// - peers query it over gRPC and act on its verdict, so an ungated match
	// here could lead peers to fence the node even though the controller
	// never processed the foreign CR.
	trust *boundary.Trust
}

// NewServer returns a new Server. trust must come from deployment-level
// configuration (see internal/utils.GetDeploymentNamespace and
// common/pkg/boundary); it fails closed when nil, refusing to serve health
// checks that could otherwise honor foreign-namespace CRs.
func NewServer(
	c client.Client,
	reader client.Reader,
	log logr.Logger,
	port int,
	certReader certificates.CertStorageReader,
	apiServerTimeout time.Duration,
	trust *boundary.Trust,
) (*Server, error) {
	if trust == nil {
		return nil, fmt.Errorf("peer health server requires a non-nil trusted-namespace boundary (fail closed)")
	}

	return &Server{
		c:                c,
		reader:           reader,
		log:              log,
		certReader:       certReader,
		port:             port,
		apiServerTimeout: apiServerTimeout,
		trust:            trust,
	}, nil
}

// Start implements Runnable for usage by manager
func (s *Server) Start(ctx context.Context) error {

	serverCreds, err := certificates.GetServerCredentialsFromCerts(s.certReader)
	if err != nil {
		s.log.Error(err, "failed to get server credentials")
		return err
	}

	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", s.port))
	if err != nil {
		s.log.Error(err, "failed to listen")
		return err
	}

	opts := []grpc.ServerOption{
		grpc.ConnectionTimeout(connectionTimeout),
		grpc.Creds(serverCreds),
	}
	grpcServer := grpc.NewServer(opts...)
	RegisterPeerHealthServer(grpcServer, s)

	errChan := make(chan error)
	go func() {
		if err := grpcServer.Serve(lis); err != nil {
			errChan <- err
		}
	}()

	s.log.Info("peer health server started")

	select {
	case err := <-errChan:
		return err
	case <-ctx.Done():
		grpcServer.Stop()
	}
	return nil
}

// IsHealthy checks if the given node is healthy
func (s *Server) IsHealthy(ctx context.Context, request *HealthRequest) (*HealthResponse, error) {
	s.log.Info("checking health for peer", "node", request.GetNodeName(), "machine", request.GetMachineName())

	nodeName := request.GetNodeName()
	if nodeName == "" {
		return nil, fmt.Errorf("empty node name in HealthRequest")
	}

	apiCtx, cancelFunc := context.WithTimeout(ctx, s.apiServerTimeout)
	defer cancelFunc()

	snrs := &v1alpha1.SelfNodeRemediationList{}
	if err := s.listWithTimeoutHandling(apiCtx, snrs); err != nil {
		s.log.Info("failed to list SelfNodeRemediations, returning ApiError", "cause", err.Error())
		return toResponse(selfNodeRemediationApis.ApiError)
	}

	// return healthy only if no SNR from a trusted namespace matches that
	// node. A foreign-namespace SNR that names this node is ignored: the
	// trusted-namespace boundary (CVE-2026-133354) applies here exactly as it
	// does in the reconcile loop. Without this check, a tenant with namespace
	// edit could create an SNR in their own namespace and cause this server
	// to report the node unhealthy to every peer that asks - peers would then
	// stop heartbeating toward it and potentially fence it, bypassing the
	// controller-side gate entirely.
	for i := range snrs.Items {
		snr := &snrs.Items[i]
		if !s.trust.IsTrusted(snr.GetNamespace()) {
			s.log.Info("ignoring SelfNodeRemediation from untrusted namespace in health check",
				"node", nodeName, "machine", request.GetMachineName(),
				"selfNodeRemediation", snr.GetName(), "namespace", snr.GetNamespace())
			continue
		}
		snrMatches, _, err := controller.IsSNRMatching(ctx, s.c, snr, nodeName, request.GetMachineName(), s.log)
		if err != nil {
			s.log.Error(err, "failed to check if SNR matches node")
			continue
		}
		if snrMatches {
			s.log.Info("found matching SNR, node is unhealthy", "node", nodeName, "machine", request.MachineName)
			return toResponse(selfNodeRemediationApis.Unhealthy)
		}
	}
	s.log.Info("no matching SNR found, node is considered healthy", "node", nodeName, "machine", request.MachineName)
	return toResponse(selfNodeRemediationApis.Healthy)
}

// listWithTimeoutHandling wraps a reader list method with additional context timeout handling.
// This is needed because we observed cases when the client code had some delay somewhere, which exceeded the
// configured timeout, and even the timeout on the caller side, causing unneeded fencing actions.
func (s *Server) listWithTimeoutHandling(apiCtx context.Context, snrs *v1alpha1.SelfNodeRemediationList) error {
	// run the list call async
	var listErr error
	listDone := make(chan struct{})
	go func() {
		// don't use cached client but the reader, because this also tests API server connectivity!
		listErr = s.reader.List(apiCtx, snrs)
		close(listDone)
	}()

	// wait until context expired or list call returned
	select {
	case <-apiCtx.Done():
		return fmt.Errorf("timed out")
	case <-listDone:
		return listErr
	}
}

func toResponse(status selfNodeRemediationApis.HealthCheckResponseCode) (*HealthResponse, error) {
	return &HealthResponse{
		Status: int32(status),
	}, nil
}
