// Copyright 2024 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	tokenv1 "github.com/stefanprodan/podinfo/pkg/api/grpc/token/v1"
	"github.com/stefanprodan/podinfo/pkg/fscache"
	"github.com/stefanprodan/podinfo/pkg/token"
)

const (
	testSecret  = "test-secret-0123456789-0123456789"
	otherSecret = "other-secret-0123456789-0123456789"
)

func tokenService(t *testing.T, secret string) *token.Service {
	t.Helper()
	key, err := token.NewStatic(secret)
	if err != nil {
		t.Fatal(err)
	}
	return token.NewService(key)
}

func TestGrpcToken(t *testing.T) {
	lis := bufconn.Listen(1024 * 1024)
	t.Cleanup(func() {
		_ = lis.Close()
	})

	srv := grpc.NewServer()
	t.Cleanup(func() {
		srv.Stop()
	})
	tokenv1.RegisterTokenServiceServer(srv, &tokenServer{tokens: tokenService(t, testSecret)})

	go func() {
		if err := srv.Serve(lis); err != nil {
			log.Fatalf("srv.Serve %v", err)
		}
	}()

	dialer := func(context.Context, string) (net.Conn, error) {
		return lis.Dial()
	}

	conn, err := grpc.NewClient("passthrough:///bufnet", grpc.WithContextDialer(dialer), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
	})

	client := tokenv1.NewTokenServiceClient(conn)
	res, err := client.TokenGenerate(context.Background(), &tokenv1.TokenGenerateRequest{})

	if _, ok := status.FromError(err); !ok {
		t.Errorf("Token Handler returned type %T, want %T", err, status.Error)
	}

	if res.GetToken() == "" {
		t.Fatalf("Handler returned no token")
	}
}

func TestGrpcTokenValidate(t *testing.T) {
	const secret = testSecret
	srv := &tokenServer{tokens: tokenService(t, secret)}

	sign := func(method jwt.SigningMethod, key any, issuer string, expiresAt time.Time) string {
		claims := &token.Claims{
			Name:      "test",
			Issuer:    issuer,
			ExpiresAt: jwt.NewNumericDate(expiresAt),
		}
		signed, err := jwt.NewWithClaims(method, claims).SignedString(key)
		if err != nil {
			t.Fatalf("signing token: %v", err)
		}
		return signed
	}
	hmac := func(key, issuer string, expiresAt time.Time) string {
		return sign(jwt.SigningMethodHS256, []byte(key), issuer, expiresAt)
	}
	future := time.Now().Add(time.Minute)
	noExpiry, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &token.Claims{
		Name:   "test",
		Issuer: "podinfo",
	}).SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("signing token: %v", err)
	}

	tests := []struct {
		name          string
		noMetadata    bool
		authorization []string
		want          codes.Code
		wantMsg       string
	}{
		{name: "valid", authorization: []string{"Bearer " + hmac(secret, "podinfo", future)}, want: codes.OK},
		{name: "no metadata", noMetadata: true, want: codes.Unauthenticated},
		{name: "missing header", want: codes.Unauthenticated},
		{name: "malformed header", authorization: []string{hmac(secret, "podinfo", future)}, want: codes.Unauthenticated},
		{name: "expired", authorization: []string{"Bearer " + hmac(secret, "podinfo", time.Now().Add(-time.Minute))}, want: codes.Unauthenticated},
		{name: "bad signature", authorization: []string{"Bearer " + hmac(otherSecret, "podinfo", future)}, want: codes.Unauthenticated},
		{name: "no expiry", authorization: []string{"Bearer " + noExpiry}, want: codes.Unauthenticated, wantMsg: "exp claim is required"},
		{name: "wrong issuer", authorization: []string{"Bearer " + hmac(secret, "other", future)}, want: codes.Unauthenticated, wantMsg: "token has invalid issuer"},
		{name: "non-HMAC signing method", authorization: []string{"Bearer " + sign(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, "podinfo", future)}, want: codes.Unauthenticated, wantMsg: "signing method none is invalid"},
		{name: "HS384", authorization: []string{"Bearer " + sign(jwt.SigningMethodHS384, []byte(secret), "podinfo", future)}, want: codes.Unauthenticated, wantMsg: "signing method HS384 is invalid"},
		{name: "HS512", authorization: []string{"Bearer " + sign(jwt.SigningMethodHS512, []byte(secret), "podinfo", future)}, want: codes.Unauthenticated, wantMsg: "signing method HS512 is invalid"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if !tt.noMetadata {
				md := metadata.MD{}
				if tt.authorization != nil {
					md.Set("authorization", tt.authorization...)
				}
				ctx = metadata.NewIncomingContext(ctx, md)
			}

			res, err := srv.TokenValidate(ctx, &tokenv1.TokenValidateRequest{})
			if code := status.Code(err); code != tt.want {
				t.Fatalf("TokenValidate returned %s (%v), want %s", code, err, tt.want)
			}
			if tt.wantMsg != "" && !strings.Contains(status.Convert(err).Message(), tt.wantMsg) {
				t.Errorf("TokenValidate returned %q, want it to contain %q", status.Convert(err).Message(), tt.wantMsg)
			}
			if tt.want != codes.OK {
				return
			}
			if res.GetToken() != "test" {
				t.Errorf("TokenValidate returned token name %q, want %q", res.GetToken(), "test")
			}
			if want := jwt.NewNumericDate(future).String(); res.GetExpiresAt() != want {
				t.Errorf("TokenValidate returned expires at %q, want %q", res.GetExpiresAt(), want)
			}
		})
	}
}

func TestGrpcTokenKeyRotation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "jwt-secret")
	if err := os.WriteFile(file, []byte(testSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := token.NewFromFile(file, zap.NewNop(), fscache.WithDebounce(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = key.Close() })
	srv := &tokenServer{logger: zap.NewNop(), tokens: token.NewService(key)}

	generate := func() string {
		t.Helper()
		res, err := srv.TokenGenerate(context.Background(), &tokenv1.TokenGenerateRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return res.GetToken()
	}
	validate := func(signed string) codes.Code {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+signed))
		_, err := srv.TokenValidate(ctx, &tokenv1.TokenValidateRequest{})
		return status.Code(err)
	}
	signedWith := func(signed, secret string) bool {
		_, err := tokenService(t, secret).Validate(signed)
		return err == nil
	}

	before := generate()
	if !signedWith(before, testSecret) {
		t.Fatal("the token was not signed with the key file content")
	}

	if err := os.WriteFile(file, []byte(otherSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for !signedWith(generate(), otherSecret) {
		if time.Now().After(deadline) {
			t.Fatal("the rewritten key was not loaded")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if code := validate(before); code != codes.OK {
		t.Errorf("token issued before the rotation: got %s, want %s", code, codes.OK)
	}

	unrelated, _, err := tokenService(t, "unrelated-secret-0123456789-0123456789").Issue("test")
	if err != nil {
		t.Fatal(err)
	}
	if code := validate(unrelated); code != codes.Unauthenticated {
		t.Errorf("token signed with an unrelated key: got %s, want %s", code, codes.Unauthenticated)
	}
}
