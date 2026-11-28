// Copyright 2024 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/stefanprodan/podinfo/pkg/api/grpc/token/v1"
	"github.com/stefanprodan/podinfo/pkg/telemetry"
	"github.com/stefanprodan/podinfo/pkg/token"
)

type tokenServer struct {
	pb.UnimplementedTokenServiceServer
	logger *zap.Logger
	tokens *token.Service
}

func (s *tokenServer) TokenGenerate(ctx context.Context, _ *pb.TokenGenerateRequest) (*pb.TokenGenerateResponse, error) {
	signed, claims, err := s.tokens.Issue("anonymous")
	if err != nil {
		s.logger.Error("Failed to generate token", zap.Error(err), telemetry.Context(ctx))
		return nil, status.Error(codes.Internal, "failed to generate token")
	}

	return &pb.TokenGenerateResponse{
		Token:     signed,
		ExpiresAt: claims.ExpiresAt.String(),
		Message:   "Token generated successfully",
	}, nil
}

func (s *tokenServer) TokenValidate(ctx context.Context, _ *pb.TokenValidateRequest) (*pb.TokenValidateResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	authorization := md.Get("authorization")
	if len(authorization) == 0 {
		return nil, status.Error(codes.Unauthenticated, "authorization bearer token required")
	}
	bearer, ok := token.Bearer(authorization[0])
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "authorization bearer token required")
	}

	claims, err := s.tokens.Validate(bearer)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}

	return &pb.TokenValidateResponse{
		Token:     claims.Name,
		ExpiresAt: claims.ExpiresAt.String(),
	}, nil
}
