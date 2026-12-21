// Copyright 2024 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"runtime"
	"strconv"

	pb "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/info/v1"
	"github.com/stefanprodan/podinfo/v7/pkg/version"
)

type infoServer struct {
	pb.UnimplementedInfoServiceServer
	config *Config
}

// Info returns the pod identity, version, UI settings and Go runtime counters.
func (s *infoServer) Info(_ context.Context, _ *pb.InfoRequest) (*pb.InfoResponse, error) {
	return &pb.InfoResponse{
		Hostname:     s.config.Hostname,
		Node:         s.config.NodeName,
		Version:      version.VERSION,
		Revision:     version.REVISION,
		Color:        s.config.UIColor,
		Logo:         s.config.UILogo,
		Message:      s.config.UIMessage,
		Goos:         runtime.GOOS,
		Goarch:       runtime.GOARCH,
		Runtime:      runtime.Version(),
		Numgoroutine: strconv.Itoa(runtime.NumGoroutine()),
		Numcpu:       strconv.Itoa(runtime.NumCPU()),
	}, nil
}
