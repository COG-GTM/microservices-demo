// Copyright 2018 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/frontend/genproto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type fakeRecommendations struct {
	pb.UnimplementedRecommendationServiceServer
	ids []string
}

func (f *fakeRecommendations) ListRecommendations(context.Context, *pb.ListRecommendationsRequest) (*pb.ListRecommendationsResponse, error) {
	return &pb.ListRecommendationsResponse{ProductIds: f.ids}, nil
}

// fakeCatalog answers later ids first so replies arrive out of order; ids starting with "bad" fail.
type fakeCatalog struct {
	pb.UnimplementedProductCatalogServiceServer
	ids         []string
	calls       atomic.Int32
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (f *fakeCatalog) GetProduct(_ context.Context, r *pb.GetProductRequest) (*pb.Product, error) {
	f.calls.Add(1)
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for m := f.maxInFlight.Load(); n > m && !f.maxInFlight.CompareAndSwap(m, n); m = f.maxInFlight.Load() {
	}
	for i, id := range f.ids {
		if id == r.Id {
			time.Sleep(time.Duration(len(f.ids)-i) * 20 * time.Millisecond)
		}
	}
	if strings.HasPrefix(r.Id, "bad") {
		return nil, status.Errorf(codes.NotFound, "no product with ID %s", r.Id)
	}
	return &pb.Product{Id: r.Id}, nil
}

func dialFake(t *testing.T, register func(*grpc.Server)) *grpc.ClientConn {
	t.Helper()
	l := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	register(s)
	go s.Serve(l)
	t.Cleanup(s.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return l.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func newRecommendationsFrontend(t *testing.T, ids []string) (*frontendServer, *fakeCatalog) {
	cat := &fakeCatalog{ids: ids}
	fe := &frontendServer{
		recommendationSvcConn: dialFake(t, func(s *grpc.Server) {
			pb.RegisterRecommendationServiceServer(s, &fakeRecommendations{ids: ids})
		}),
		productCatalogSvcConn: dialFake(t, func(s *grpc.Server) { pb.RegisterProductCatalogServiceServer(s, cat) }),
	}
	return fe, cat
}

func TestGetRecommendationsKeepsOrderAndShowsFirstFour(t *testing.T) {
	fe, cat := newRecommendationsFrontend(t, []string{"p1", "p2", "p3", "p4", "p5"})
	got, err := fe.getRecommendations(context.Background(), "u", nil)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, p := range got {
		ids = append(ids, p.GetId())
	}
	if strings.Join(ids, ",") != "p1,p2,p3,p4" {
		t.Errorf("got %v, want [p1 p2 p3 p4]", ids)
	}
	if n := cat.calls.Load(); n != 5 {
		t.Errorf("GetProduct called %d times, want 5", n)
	}
	if n := cat.maxInFlight.Load(); n < 2 {
		t.Errorf("at most %d GetProduct calls overlapped, want lookups to run concurrently", n)
	}
}

func TestGetRecommendationsFailsOnUnknownFifthID(t *testing.T) {
	fe, _ := newRecommendationsFrontend(t, []string{"p1", "p2", "p3", "p4", "bad5"})
	got, err := fe.getRecommendations(context.Background(), "u", nil)
	if got != nil || err == nil || !strings.Contains(err.Error(), "failed to get recommended product info (#bad5)") {
		t.Errorf("got %v, %v; want nil and the #bad5 failure", got, err)
	}
}

func TestGetRecommendationsReturnsLowestIndexError(t *testing.T) {
	fe, _ := newRecommendationsFrontend(t, []string{"p1", "bad2", "p3", "bad4"})
	_, err := fe.getRecommendations(context.Background(), "u", nil)
	if err == nil || !strings.Contains(err.Error(), "failed to get recommended product info (#bad2)") {
		t.Errorf("got error %v, want the #bad2 failure", err)
	}
}

func TestGetRecommendationsEmpty(t *testing.T) {
	fe, cat := newRecommendationsFrontend(t, nil)
	got, err := fe.getRecommendations(context.Background(), "u", nil)
	if err != nil || len(got) != 0 || cat.calls.Load() != 0 {
		t.Errorf("got %v, %v, %d calls; want empty, nil, 0", got, err, cat.calls.Load())
	}
}
