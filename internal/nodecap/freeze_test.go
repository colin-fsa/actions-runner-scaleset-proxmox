package nodecap

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	proxmox "github.com/luthermonson/go-proxmox"
	"github.com/stretchr/testify/require"
)

// A freeze volume stops paced starts and clones on an otherwise roomy host, an
// unreadable listing counts as frozen, and leaving the option unset asks nothing.
func TestFreezeVolumeStopsAdmission(t *testing.T) {
	const volume = "local:snippets/proxmox-fleet-freeze"
	var listing atomic.Value
	var reads atomic.Int64
	listing.Store("absent")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cluster/resources":
			writeJSON(w, map[string]any{"data": []map[string]any{nodeRow("pve1", 100*gib, 100)}})
		case "/nodes/pve1/status":
			writeJSON(w, map[string]any{"data": map[string]any{"cpu": .1, "memory": map[string]any{"available": 80 * gib, "used": 20 * gib, "total": 100 * gib}}})
		case "/nodes/pve1/storage/local/content":
			reads.Add(1)
			require.Equal(t, "snippets", r.URL.Query().Get("content"))
			rows := []map[string]any{{"volid": "local:snippets/other"}}
			switch listing.Load() {
			case "error":
				w.WriteHeader(http.StatusInternalServerError)
				return
			case "null":
				w.WriteHeader(http.StatusBadGateway)
				writeJSON(w, map[string]any{"data": nil})
				return
			case "empty":
				rows = []map[string]any{}
			case "present":
				rows = append(rows, map[string]any{"volid": volume})
			}
			writeJSON(w, map[string]any{"data": rows})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	for _, paced := range []bool{true, false} {
		opts := Options{Refresh: time.Minute, ReservationTTL: time.Minute, MemoryMode: MemoryModeHostAvailable,
			ReserveFraction: .15, FreezeVolume: volume, Log: quietLogger()}
		if paced {
			opts.PacedStartLimit, opts.PacedStartInterval = 2, 15*time.Second
		}
		for i, tc := range []struct {
			listing string
			want    bool
		}{{"absent", true}, {"present", false}, {"error", false}, {"null", false}, {"empty", true}, {"absent", true}} {
			listing.Store(tc.listing)
			a, err := New(proxmox.NewClient(srv.URL), opts)
			require.NoError(t, err)
			shape := Shape{MemoryBytes: 10 * gib, VCPUs: 4}
			var ok bool
			if paced {
				_, ok, err = a.ReserveExistingForPacedStart(t.Context(), "pve1", shape, 10001+i, time.Now(), false)
			} else {
				_, ok, err = a.Reserve(t.Context(), "pve1", shape)
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, ok, "paced=%v case %d", paced, i)
			require.Equal(t, !tc.want, a.Frozen(t.Context(), "pve1"), "paced=%v case %d", paced, i)
		}
	}

	// A claim already held for the same guest does not carry a start past the freeze.
	listing.Store("absent")
	a, err := New(proxmox.NewClient(srv.URL), Options{Refresh: time.Minute, ReservationTTL: time.Minute, MemoryMode: MemoryModeHostAvailable,
		ReserveFraction: .15, FreezeVolume: volume, PacedStartLimit: 2, PacedStartInterval: 15 * time.Second, Log: quietLogger()})
	require.NoError(t, err)
	created, shape := time.Now(), Shape{MemoryBytes: 10 * gib, VCPUs: 4}
	claim, ok, err := a.ReserveExistingForPacedStart(t.Context(), "pve1", shape, 10001, created, false)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, claim.(interface{ BeginStart() bool }).BeginStart())
	listing.Store("present")
	a.cache.DeleteAll()
	_, ok, err = a.ReserveExistingForPacedStart(t.Context(), "pve1", shape, 10001, created, false)
	require.NoError(t, err)
	require.False(t, ok)

	// The same accountant admits again once the file is gone.
	listing.Store("absent")
	a.cache.DeleteAll()
	require.False(t, a.Frozen(t.Context(), "pve1"))
	_, ok, err = a.ReserveExistingForPacedStart(t.Context(), "pve1", shape, 10001, created, false)
	require.NoError(t, err)
	require.True(t, ok)

	reads.Store(0)
	a, err = New(proxmox.NewClient(srv.URL), Options{Refresh: time.Minute, MemoryMode: MemoryModeHostAvailable, Log: quietLogger()})
	require.NoError(t, err)
	_, err = a.Snapshot(t.Context())
	require.NoError(t, err)
	require.False(t, a.Frozen(t.Context(), "pve1"))
	require.Zero(t, reads.Load())
}
