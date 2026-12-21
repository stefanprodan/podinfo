// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"net"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"

	podv1 "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/pod/v1"
)

func TestGrpcPod(t *testing.T) {
	t.Setenv("PODINFO_TEST_PLAIN", "plain")
	t.Setenv("PODINFO_TEST_PASSWORD", "s3cret")

	lis := bufconn.Listen(1024 * 1024)
	t.Cleanup(func() { _ = lis.Close() })

	srv := grpc.NewServer()
	t.Cleanup(srv.Stop)
	podv1.RegisterPodServiceServer(srv, &podServer{config: NewMockGrpcServer().config})
	go func() { _ = srv.Serve(lis) }()

	dialer := func(context.Context, string) (net.Conn, error) { return lis.Dial() }
	conn, err := grpc.NewClient("passthrough:///bufnet", grpc.WithContextDialer(dialer), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-test", "podinfo", "x-spiffe-id", "spiffe://example.org/forged", "authorization", "Bearer s3cret")
	res, err := podv1.NewPodServiceClient(conn).Pod(ctx, &podv1.PodRequest{})
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}

	if res.GetHostname() != "localhost" {
		t.Errorf("hostname = %q, want %q", res.GetHostname(), "localhost")
	}
	if res.GetNode() != "node-1" {
		t.Errorf("node = %q, want %q", res.GetNode(), "node-1")
	}
	if res.GetRuntime() == "" || res.GetNumCpu() == "" {
		t.Errorf("runtime fields missing: %v", res)
	}
	if got := res.GetEnv()["PODINFO_TEST_PLAIN"]; got != "plain" {
		t.Errorf("env PODINFO_TEST_PLAIN = %q, want %q", got, "plain")
	}
	if got := res.GetEnv()["PODINFO_TEST_PASSWORD"]; got != "[REDACTED]" {
		t.Errorf("env PODINFO_TEST_PASSWORD = %q, want it masked", got)
	}
	if got := res.GetHeaders()["x-test"].GetValues(); !slices.Equal(got, []string{"podinfo"}) {
		t.Errorf("header x-test = %v, want [podinfo]", got)
	}
	if got := res.GetHeaders()["authorization"].GetValues(); !slices.Equal(got, []string{"[REDACTED]"}) {
		t.Errorf("header authorization = %v, want it masked", got)
	}
	for name := range res.GetHeaders() {
		if strings.HasPrefix(name, ":") {
			t.Errorf("pseudo-header %s echoed", name)
		}
	}
	if got, ok := res.GetHeaders()["x-spiffe-id"]; ok {
		t.Errorf("client-supplied x-spiffe-id echoed: %v", got)
	}
}
