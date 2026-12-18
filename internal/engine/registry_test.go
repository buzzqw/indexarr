package engine

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

type stubConnector struct{}

func (stubConnector) Capabilities() Capabilities { return Capabilities{Protocol: ProtocolTorrent} }
func (stubConnector) Search(context.Context, SearchRequest) ([]Item, error) {
	return nil, nil
}
func (stubConnector) Latest(context.Context, LatestRequest) ([]Item, error) { return nil, nil }
func (stubConnector) Download(context.Context, Item) (Payload, error)       { return Payload{}, nil }
func (stubConnector) Test(context.Context) (TestResult, error)              { return TestResult{OK: true}, nil }

func stubFactory(Config) (Connector, error) { return stubConnector{}, nil }

func TestRegistryConnector(t *testing.T) {
	registry := NewRegistry()
	if err := registry.RegisterConnector("native", stubFactory); err != nil {
		t.Fatalf("RegisterConnector: %v", err)
	}
	if err := registry.RegisterConnector("native", stubFactory); err == nil {
		t.Fatal("duplicate connector registration succeeded")
	}
	if err := registry.RegisterConnector("", stubFactory); err == nil {
		t.Error("empty connector name accepted")
	}
	if err := registry.RegisterConnector("nil", nil); err == nil {
		t.Error("nil factory accepted")
	}

	connector, ok := registry.Connector("native")
	if !ok || connector == nil {
		t.Fatal("Connector did not return the registered connector")
	}
	if _, ok := registry.Connector("missing"); ok {
		t.Error("unknown connector found")
	}

	built, err := registry.NewConnector("native", Config{Indexer: IndexerRef{Slug: "test"}})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if built == nil {
		t.Error("NewConnector returned nil")
	}
	if _, err := registry.NewConnector("missing", Config{}); err == nil {
		t.Error("NewConnector accepted an unknown name")
	}
}

func TestRegistryConnectorConcurrency(t *testing.T) {
	registry := NewRegistry()
	const (
		goroutines = 64
		names      = 8
	)
	var (
		wg      sync.WaitGroup
		success atomic.Int64
	)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("connector-%d", i%names)
			if err := registry.RegisterConnector(name, stubFactory); err == nil {
				success.Add(1)
			}
			_, _ = registry.Factory(name)
			_, _ = registry.Connector(name)
		}(i)
	}
	wg.Wait()

	if got := success.Load(); got != names {
		t.Errorf("successful registrations = %d, want %d", got, names)
	}
	for i := 0; i < names; i++ {
		if _, ok := registry.Connector(fmt.Sprintf("connector-%d", i)); !ok {
			t.Errorf("connector-%d was not registered", i)
		}
	}
}
