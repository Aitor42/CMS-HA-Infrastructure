package utils

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/testutil"
)

func TestSyncClocksFailsWhenAnyHostFails(t *testing.T) {
	cfg := failoverConfig()
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, host, _ string) (string, string, int, error) {
			if host == cfg.Nodes.Masters[0].IP {
				return "", "ssh failed", 255, errors.New("connection refused")
			}
			return "", "", 0, nil
		},
	}
	if err := SyncClocks(t.Context(), cfg, fake); err == nil {
		t.Fatal("SyncClocks returned nil despite a host failing")
	}
}

func TestRepairK8sFailsWhenNodesRemainNotReady(t *testing.T) {
	cfg := &config.Config{
		Nodes: config.NodesConfig{
			Masters: []config.NodeDetail{{Name: "m1", IP: "10.0.0.11"}},
		},
	}
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, _, cmd string) (string, string, int, error) {
			if strings.HasPrefix(cmd, "kubectl get nodes") {
				return "m1   NotReady   control-plane   10m   v1.29\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := RepairK8s(ctx, cfg, fake); err == nil || !strings.Contains(err.Error(), "NotReady") {
		t.Fatalf("RepairK8s = %v, want NotReady error", err)
	}
}

func TestRepairK8sFallsBackToSurvivingMasterForKubectl(t *testing.T) {
	cfg := &config.Config{
		Nodes: config.NodesConfig{
			Masters: []config.NodeDetail{
				{Name: "m1", IP: "10.0.0.11"},
				{Name: "m2", IP: "10.0.0.12"},
			},
		},
	}
	fake := &testutil.FakeExecutor{
		RunFunc: func(_ context.Context, host, cmd string) (string, string, int, error) {
			if host == "10.0.0.11" && strings.HasPrefix(cmd, "kubectl get nodes") {
				return "", "connection refused", 1, errors.New("master1 api down")
			}
			if host == "10.0.0.12" && strings.HasPrefix(cmd, "kubectl get nodes") {
				return "m1   Ready   control-plane   10m   v1.29\nm2   Ready   control-plane   10m   v1.29\n", "", 0, nil
			}
			return "", "", 0, nil
		},
	}
	if err := RepairK8s(t.Context(), cfg, fake); err != nil {
		t.Fatalf("RepairK8s failed despite surviving master2: %v", err)
	}
}
