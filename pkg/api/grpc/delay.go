// Copyright 2024 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"time"

	pb "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/delay/v1"
	"github.com/stefanprodan/podinfo/v7/pkg/api/limits"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type delayServer struct {
	pb.UnimplementedDelayServiceServer
	config *Config
	logger *zap.Logger
}

// Delay waits the requested seconds, or returns the context status if the call ends first.
func (s *delayServer) Delay(ctx context.Context, req *pb.DelayRequest) (*pb.DelayResponse, error) {
	seconds := req.GetSeconds()
	if seconds < 0 || seconds > limits.MaxDelaySeconds {
		return nil, status.Errorf(codes.InvalidArgument, "seconds %d is out of range", seconds)
	}
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()

	select {
	case <-timer.C:
		return &pb.DelayResponse{Message: req.GetSeconds()}, nil
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}
