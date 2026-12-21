// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"io/fs"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	storev1 "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/store/v1"
	"github.com/stefanprodan/podinfo/v7/pkg/store"
	"github.com/stefanprodan/podinfo/v7/pkg/telemetry"
)

type storeServer struct {
	storev1.UnimplementedStoreServiceServer
	store  *store.Store
	logger *zap.Logger
}

// Write stores the content under its SHA1 hash and returns the hash; a body over the limit gets ResourceExhausted.
func (s *storeServer) Write(ctx context.Context, req *storev1.WriteRequest) (*storev1.WriteResponse, error) {
	if err := checkBodySize(len(req.GetContent())); err != nil {
		return nil, err
	}
	hash, err := s.store.Write(ctx, req.GetContent())
	if err != nil {
		s.logger.Warn("writing file failed", zap.Error(err), telemetry.Context(ctx))
		return nil, status.Error(codes.Internal, "writing file failed")
	}
	return &storev1.WriteResponse{Hash: hash}, nil
}

// Read returns the content stored under the hash: InvalidArgument for a malformed hash, NotFound if no file exists.
func (s *storeServer) Read(ctx context.Context, req *storev1.ReadRequest) (*storev1.ReadResponse, error) {
	content, err := s.store.Read(ctx, req.GetHash())
	if errors.Is(err, store.ErrInvalidHash) {
		return nil, status.Error(codes.InvalidArgument, "invalid hash")
	}
	if err != nil {
		s.logger.Warn("reading file failed", zap.Error(err), telemetry.Context(ctx))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, status.Error(codes.NotFound, "file not found")
		}
		return nil, status.Error(codes.Internal, "reading file failed")
	}
	return &storev1.ReadResponse{Content: content}, nil
}
