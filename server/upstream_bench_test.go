package server

import (
	"fmt"
	"slices"
	"testing"

	"github.com/garinasset/updns/config"
)

func TestUpstreamNamesSnapshotIsIndependent(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.UpstreamDNS = []config.UpstreamDNS{{Name: "local"}, {Name: "remote"}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	names := srv.upstreamNamesSnapshot()
	srv.upstreamMu.Lock()
	srv.cfg.UpstreamDNS[0].Name = "changed"
	srv.upstreamMu.Unlock()
	if !slices.Equal(names, []string{"local", "remote"}) {
		t.Fatalf("snapshot changed with upstream configuration: %q", names)
	}
}

func BenchmarkConcurrentDefaultUpstreamNames(b *testing.B) {
	cfg := config.DefaultConfig()
	for i := 0; i < 8; i++ {
		cfg.UpstreamDNS = append(cfg.UpstreamDNS, config.UpstreamDNS{Name: fmt.Sprintf("upstream-%d", i)})
	}
	srv, err := NewServer(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer srv.Stop()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			names := srv.upstreamNamesSnapshot()
			if len(names) != 8 {
				b.Error("unexpected upstream count")
			}
		}
	})
}
