package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	proxmox "github.com/luthermonson/go-proxmox"
	"github.com/stretchr/testify/require"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/config"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
)

type clientOnlyProv struct {
	provisioner.Provisioner
	cli *proxmox.Client
}

func (p clientOnlyProv) Client() *proxmox.Client { return p.cli }

// The configured volume must reach the accountant, through the method the pool
// looks up at run time: a break in either would turn the freeze off silently.
func TestFreezeVolumeReachesTheAccountant(t *testing.T) {
	const volume = "local:snippets/proxmox-fleet-freeze"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cluster/resources":
			writeJSONResp(w, http.StatusOK, map[string]any{"data": []map[string]any{{"type": "node", "node": "pve1", "status": "online", "maxmem": 1 << 36, "maxcpu": 16}}})
		case "/nodes/pve1/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"data": map[string]any{"cpu": .1, "memory": map[string]any{"available": 1 << 35, "used": 1 << 35, "total": 1 << 36}}})
		case "/nodes/pve1/storage/local/content":
			writeJSONResp(w, http.StatusOK, map[string]any{"data": []map[string]any{{"volid": volume}}})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	for _, v := range []string{volume, ""} {
		cfg := &config.Config{}
		cfg.Pool.Capacity = config.CapacityConfig{Enabled: true, MemoryMode: config.MemoryModeHostAvailable, FreezeVolume: v}
		acct, err := buildCapacityAccountant(cfg, clientOnlyProv{cli: proxmox.NewClient(srv.URL)}, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		f, ok := acct.(interface {
			Frozen(context.Context, string) bool
		})
		require.True(t, ok)
		require.Equal(t, v != "", f.Frozen(t.Context(), "pve1"))
	}
}
