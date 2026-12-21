// Copyright 2024 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/token/v1"
	"github.com/stefanprodan/podinfo/v7/pkg/telemetry"
	"github.com/stefanprodan/podinfo/v7/pkg/token"
)

type tokenServer struct {
	pb.UnimplementedTokenServiceServer
	logger *zap.Logger
	tokens *token.Service
}

// TokenGenerate issues a signed JWT; a negative or overflowing ttl_seconds or an invalid request gets InvalidArgument.
func (s *tokenServer) TokenGenerate(ctx context.Context, req *pb.TokenGenerateRequest) (*pb.TokenGenerateResponse, error) {
	seconds := req.GetTtlSeconds()
	if seconds < 0 || seconds > math.MaxInt64/int64(time.Second) {
		return nil, status.Errorf(codes.InvalidArgument, "ttl_seconds %d is out of range", seconds)
	}
	extra := make(map[string]any, len(req.GetClaims()))
	for name, value := range req.GetClaims() {
		extra[name] = value
	}

	signed, claims, err := s.tokens.Issue(token.Request{
		Subject:  req.GetSubject(),
		Audience: req.GetAudience(),
		TTL:      time.Duration(seconds) * time.Second,
		Claims:   extra,
	})
	if errors.Is(err, token.ErrInvalidRequest) {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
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

// TokenValidate checks the bearer token in the authorization metadata: Unauthenticated if it is missing or invalid, PermissionDenied if the audience or a required claim does not match.
func (s *tokenServer) TokenValidate(ctx context.Context, req *pb.TokenValidateRequest) (*pb.TokenValidateResponse, error) {
	required := req.GetClaims()
	if _, ok := required[""]; ok {
		return nil, status.Error(codes.InvalidArgument, "a required claim has no name")
	}

	md, _ := metadata.FromIncomingContext(ctx)
	authorization := md.Get("authorization")
	if len(authorization) == 0 {
		return nil, status.Error(codes.Unauthenticated, "authorization bearer token required")
	}
	bearer, ok := token.Bearer(authorization[0])
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "authorization bearer token required")
	}

	claims, err := s.tokens.Validate(ctx, bearer)
	if errors.Is(err, token.ErrAudience) {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}

	if audience := req.GetAudience(); audience != "" && !claims.HasAudience(audience) {
		return nil, status.Errorf(codes.PermissionDenied, "the token lacks the audience %q", audience)
	}
	for _, name := range slices.Sorted(maps.Keys(required)) {
		if !claims.HasClaim(name, required[name]) {
			return nil, status.Errorf(codes.PermissionDenied, "the token lacks the claim %s with the value %q", name, required[name])
		}
	}

	res := &pb.TokenValidateResponse{
		Token:     claims.Subject,
		ExpiresAt: claims.ExpiresAt.String(),
		Subject:   claims.Subject,
		Issuer:    claims.Issuer,
		Audience:  claims.Audience,
		Claims:    claims.ExtraStrings(),
	}
	if claims.IssuedAt != nil {
		res.IssuedAt = claims.IssuedAt.String()
	}
	return res, nil
}
