// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	tokenv1 "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/token/v1"
	"github.com/stefanprodan/podinfo/v7/pkg/token"
)

func TestGrpcTokenECKey(t *testing.T) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "tls.key")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := token.NewFromFile(file, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = key.Close() })
	srv := &tokenServer{logger: zap.NewNop(), tokens: token.NewService(key)}

	issued, err := srv.TokenGenerate(context.Background(), &tokenv1.TokenGenerateRequest{
		Subject:  "alice",
		Audience: []string{"backend"},
		Claims:   map[string]string{"role": "admin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The header of an ES256 token starts with {"alg":"ES256".
	if !strings.HasPrefix(issued.GetToken(), "eyJhbGciOiJFUzI1NiIs") {
		t.Fatalf("got the token %s, want an ES256 header", issued.GetToken())
	}

	tests := []struct {
		name string
		req  *tokenv1.TokenValidateRequest
		want codes.Code
	}{
		{name: "no requirement", req: &tokenv1.TokenValidateRequest{}, want: codes.OK},
		{name: "audience and claim", req: &tokenv1.TokenValidateRequest{Audience: "backend", Claims: map[string]string{"role": "admin", "sub": "alice"}}, want: codes.OK},
		{name: "other audience", req: &tokenv1.TokenValidateRequest{Audience: "frontend"}, want: codes.PermissionDenied},
		{name: "other claim value", req: &tokenv1.TokenValidateRequest{Audience: "backend", Claims: map[string]string{"role": "user"}}, want: codes.PermissionDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := srv.TokenValidate(bearer(issued.GetToken()), tt.req)
			if got := status.Code(err); got != tt.want {
				t.Fatalf("got %s, want %s: %v", got, tt.want, err)
			}
			if tt.want != codes.OK {
				return
			}
			if res.GetSubject() != "alice" || len(res.GetAudience()) != 1 || res.GetAudience()[0] != "backend" || res.GetClaims()["role"] != "admin" {
				t.Errorf("got %v, want the claims of the request", res)
			}
		})
	}
}
