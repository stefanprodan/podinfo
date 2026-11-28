// Copyright 2024 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/stefanprodan/podinfo/pkg/api/grpc/token/v1"
	"github.com/stefanprodan/podinfo/pkg/jwtkey"
	"github.com/stefanprodan/podinfo/pkg/telemetry"
)

type tokenServer struct {
	pb.UnimplementedTokenServiceServer
	logger *zap.Logger
	jwtKey *jwtkey.Key
}

type jwtCustomClaims struct {
	Name string `json:"name"`
	jwt.RegisteredClaims
}

func (s *tokenServer) TokenGenerate(ctx context.Context, _ *pb.TokenGenerateRequest) (*pb.TokenGenerateResponse, error) {
	user := "anonymous"
	expiresAt := time.Now().Add(jwtkey.TokenLifetime)

	claims := &jwtCustomClaims{
		user,
		jwt.RegisteredClaims{
			Issuer:    "podinfo",
			ExpiresAt: jwt.NewNumericDate(expiresAt),
		},
	}

	t, err := s.jwtKey.Sign(claims)
	if err != nil {
		s.logger.Error("Failed to generate token", zap.Error(err), telemetry.Context(ctx))
		return nil, status.Error(codes.Internal, "failed to generate token")
	}

	var result = pb.TokenGenerateResponse{
		Token:     t,
		ExpiresAt: claims.ExpiresAt.String(),
		Message:   "Token generated successfully",
	}

	return &result, nil
}

func (s *tokenServer) TokenValidate(ctx context.Context, _ *pb.TokenValidateRequest) (*pb.TokenValidateResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	authorization := md.Get("authorization")
	if len(authorization) == 0 {
		return nil, status.Error(codes.Unauthenticated, "authorization bearer token required")
	}

	bearerToken := strings.Split(authorization[0], " ")
	if len(bearerToken) != 2 || !strings.EqualFold(bearerToken[0], "bearer") {
		return nil, status.Error(codes.Unauthenticated, "authorization bearer token required")
	}

	claims := jwtCustomClaims{}
	token, err := s.jwtKey.Parse(bearerToken[1], &claims)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}

	if !token.Valid {
		return nil, status.Error(codes.Unauthenticated, "invalid authorization token")
	}

	if claims.Issuer != "podinfo" {
		return nil, status.Error(codes.Unauthenticated, "invalid issuer")
	}

	if claims.ExpiresAt == nil {
		return nil, status.Error(codes.Unauthenticated, "token expiry required")
	}

	return &pb.TokenValidateResponse{
		Token:     claims.Name,
		ExpiresAt: claims.ExpiresAt.String(),
	}, nil
}
