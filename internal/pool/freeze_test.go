package pool

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
)

type freezableAdmitter struct {
	*pacedAdmitterStub
	frozen atomic.Bool
}

func (a *freezableAdmitter) Frozen(context.Context, string) bool { return a.frozen.Load() }

// submittingProv passes clones through the submission gate, as Proxmox does.
type submittingProv struct {
	*fakeProv
	beforeSubmit func()
	attempts     atomic.Int64
	submitted    atomic.Int64
}

func (p *submittingProv) Clone(ctx context.Context, o provisioner.CloneOptions) (*provisioner.VM, error) {
	p.attempts.Add(1)
	p.beforeSubmit()
	if err := o.Submission(ctx, func(context.Context) error { p.submitted.Add(1); return nil }); err != nil {
		return nil, err
	}
	return p.fakeProv.Clone(ctx, o)
}

// A stopped linked clone passes no memory admission, so the freeze must stop it
// both before it is dispatched and while it waits for the clone window.
func TestFreezeStopsWarmClones(t *testing.T) {
	for name, tc := range map[string]struct {
		before, queued bool
		want           int64
	}{
		"not frozen":                {false, false, 1},
		"frozen before dispatch":    {true, true, 0},
		"frozen while clone queued": {false, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			st := newTestStore(t)
			adm := &freezableAdmitter{pacedAdmitterStub: &pacedAdmitterStub{fakeAdmitter: newFakeAdmitter(map[string]uint64{"pve1": 64 * gib})}}
			adm.frozen.Store(tc.before)
			prov := &submittingProv{fakeProv: &fakeProv{}, beforeSubmit: func() { adm.frozen.Store(tc.queued) }}
			m := newTestManager(t, st, prov, Config{
				Profiles: []ProfileSettings{{Name: "p", MemoryMB: 4096, MaxConcurrentRunners: 10}},
				Capacity: adm, LinkedClones: true, WindowsBootBudget: NewHostBootBudget(2, time.Millisecond, 0),
			})
			t.Cleanup(m.Close)

			m.runClone("p", store.PoolKindWarm, false, nil, func() {})
			require.Equal(t, tc.before, prov.attempts.Load() == 0, "a standing freeze must not churn rows through the clone path")
			require.Equal(t, tc.want, prov.submitted.Load())
			require.Eventually(t, func() bool {
				rows, err := st.List()
				return err == nil && int64(len(rows)) == tc.want
			}, 2*time.Second, 10*time.Millisecond, "a refused clone leaves no row behind")
		})
	}
}
