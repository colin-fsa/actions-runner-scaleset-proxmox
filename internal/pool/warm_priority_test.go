package pool

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
	"github.com/stretchr/testify/require"
)

func TestWarmAndColdShareRollingPowerWindowUnderBacklog(t *testing.T) {
	const interval = 30 * time.Millisecond
	const limit = 2
	b := NewHostBootBudget(limit, interval, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	type submission struct {
		warm bool
		at   time.Time
	}
	const warmCount, coldCount = 10, 4
	posted := make(chan submission, warmCount+coldCount)
	done := make(chan error, warmCount+coldCount)
	start := make(chan struct{})
	enqueue := func(warm bool) {
		go func() {
			<-start
			done <- b.dispatch(ctx, "pve1", warm, false, func(mark func()) error {
				mark()
				posted <- submission{warm, time.Now()}
				return nil
			})
		}()
	}
	for range warmCount {
		enqueue(true)
	}
	for range coldCount {
		enqueue(false)
	}
	close(start)

	for range warmCount + coldCount {
		require.NoError(t, <-done)
	}
	var ordered []submission
	for range warmCount + coldCount {
		ordered = append(ordered, <-posted)
	}
	for i := limit; i < len(ordered); i++ {
		require.GreaterOrEqual(t, ordered[i].at.Sub(ordered[i-limit].at), interval,
			"warm and cold power POSTs cannot exceed the combined budget")
	}
	seenWarm, seenCold := 0, 0
	coldBeforeWarmFinished := false
	for _, p := range ordered {
		if p.warm {
			seenWarm++
		} else {
			seenCold++
			coldBeforeWarmFinished = coldBeforeWarmFinished || seenWarm < warmCount
		}
	}
	require.Equal(t, warmCount, seenWarm)
	require.Equal(t, coldCount, seenCold)
	require.True(t, coldBeforeWarmFinished, "sustained warm demand must not starve ready cold power")
}

func TestWaitingPowerWorkerRefreshesItsSample(t *testing.T) {
	const interval = 50 * time.Millisecond
	b := NewHostBootBudget(1, interval, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	prepared, proceed := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	samples := 0
	go func() {
		done <- b.dispatchPrepared(ctx, "pve1", true, false, func(ctx context.Context) error {
			samples++
			if samples == 1 {
				close(prepared)
				select {
				case <-proceed:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}, func(mark func()) error {
			mark()
			return nil
		})
	}()
	<-prepared
	require.NoError(t, b.paceAction(ctx, "pve1", nil), "another start wins during the original sample")
	close(proceed)
	require.NoError(t, <-done)
	require.Equal(t, 2, samples, "the delayed warm POST must use a fresh sample")
}

func TestWarmPriorityForContemporaneousSubmission(t *testing.T) {
	b := NewHostBootBudget(2, time.Nanosecond, 0)
	n := b.node("pve1")
	n.pace.Lock()
	var mu sync.Mutex
	var order []string
	submit := func(kind string) func(func()) error {
		return func(mark func()) error { mark(); mu.Lock(); order = append(order, kind); mu.Unlock(); return nil }
	}
	done := make(chan error, 2)
	go func() { done <- b.paceAction(t.Context(), "pve1", submit("cold")) }()
	go func() { done <- b.warmAction(t.Context(), "pve1", submit("warm")) }()
	require.Eventually(t, func() bool { return n.warmWaiting.Load() == 1 }, time.Second, time.Millisecond)
	n.pace.Unlock()
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	require.Equal(t, []string{"warm", "cold"}, order)
}

func TestWarmAndCloneSubmissionRespectRecoveryAndCancellation(t *testing.T) {
	for _, warm := range []bool{false, true} {
		b := NewHostBootBudget(2, time.Nanosecond, 0)
		b.RequireRecovery(true)
		called := false
		action := func(func()) error { called = true; return nil }
		require.ErrorIs(t, b.dispatch(t.Context(), "pve1", warm, !warm, action), errStartCapacityDeferred)
		require.False(t, called)
		b.RequireRecovery(false)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, b.dispatch(ctx, "pve1", warm, !warm, action), context.Canceled)
		require.False(t, called)
		require.NoError(t, b.dispatch(t.Context(), "pve1", warm, !warm, action))
		require.True(t, called)
	}
}

func TestClonePostClockIndependentOfWarmAndColdPower(t *testing.T) {
	b := NewHostBootBudget(2, time.Hour, 0)
	require.NoError(t, b.warmAction(t.Context(), "pve1", nil))
	require.NoError(t, b.paceAction(t.Context(), "pve1", nil))

	// Both clone slots remain usable even with a full power window.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for range 2 {
		require.NoError(t, b.dispatch(ctx, "pve1", false, true, nil))
	}
	n := b.node("pve1")
	n.pace.Lock()
	require.Len(t, n.starts.times, 2, "clones cannot add power entries")
	require.Len(t, n.clones.times, 2)
	n.pace.Unlock()
}

type stoppedCloneBarrier struct {
	*heldBootProv
	cloneEntered chan struct{}
	cloneRelease chan struct{}
}

func (p *stoppedCloneBarrier) Clone(ctx context.Context, opts provisioner.CloneOptions) (*provisioner.VM, error) {
	close(p.cloneEntered)
	select {
	case <-p.cloneRelease:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return p.fakeProv.Clone(ctx, opts)
}

func TestPacedCloneDoesNotOccupyWarmReadinessSlots(t *testing.T) {
	st := newTestStore(t)
	adm := &pacedAdmitterStub{fakeAdmitter: newFakeAdmitter(map[string]uint64{"pve1": 32 * gib}), allow: true}
	p := &stoppedCloneBarrier{heldBootProv: &heldBootProv{fakeProv: &fakeProv{}, entered: make(chan int, 4), release: make(chan struct{})}, cloneEntered: make(chan struct{}), cloneRelease: make(chan struct{})}
	// The late cold start should wait for the warm power entry to expire
	// after the held clone is released, rather than stalling test teardown.
	b := NewHostBootBudget(1, 50*time.Millisecond, 0)
	m := newTestManager(t, st, p, Config{Capacity: adm, WindowsBootBudget: b, Profiles: []ProfileSettings{{Name: "p", MemoryMB: 4096, MaxConcurrentRunners: 10}}})
	t.Cleanup(m.Close)
	seedWarmRow(t, st, 60001, "p")
	done := make(chan struct{})
	go func() { defer close(done); m.runClone("p", store.PoolKindHot, true, nil, func() {}) }()
	<-p.cloneEntered
	// Saturate the legacy host slot too: the accountant, rather than a slot
	// held by a readiness worker, now bounds starts in the paced path.
	release, ok := b.tryAcquire("pve1")
	require.True(t, ok)
	defer release()
	m.promoteN(t.Context(), "p", 1)
	select {
	case id := <-p.entered:
		require.Equal(t, 60001, id)
	case <-time.After(time.Second):
		t.Fatal("warm blocked behind cloning or a readiness slot")
	}
	close(p.release)
	m.wg.Wait()
	close(p.cloneRelease)
	<-done
}

func TestColdWaiterRechecksLeaderFenceBeforeSubmission(t *testing.T) {
	b := NewHostBootBudget(2, 30*time.Millisecond, 0)
	require.NoError(t, b.paceAction(t.Context(), "pve1", nil))
	// Recovery begins after an earlier POST, while the next POST must wait.
	b.RequireRecovery(true)
	submitted := false
	require.ErrorIs(t, b.paceAction(t.Context(), "pve1", func(mark func()) error { submitted = true; mark(); return nil }), errStartCapacityDeferred)
	require.False(t, submitted)
	b.RequireRecovery(false)
	require.NoError(t, b.warmAction(t.Context(), "pve1", func(mark func()) error { mark(); return nil }))
}

type cloneGateProv struct {
	*fakeProv
	before    func(provisioner.CloneOptions)
	submitted bool
}

func (p *cloneGateProv) Clone(ctx context.Context, opts provisioner.CloneOptions) (*provisioner.VM, error) {
	p.before(opts)
	if err := opts.Submission(ctx, func(context.Context) error { p.submitted = true; return nil }); err != nil {
		return nil, err
	}
	return p.fakeProv.Clone(ctx, opts)
}

func TestDelayedCloneCannotSubmitForReplacedGeneration(t *testing.T) {
	st := newTestStore(t)
	adm := &pacedAdmitterStub{fakeAdmitter: newFakeAdmitter(map[string]uint64{"pve1": 32 * gib}), allow: true}
	p := &cloneGateProv{fakeProv: &fakeProv{}}
	var replacement *store.VM
	p.before = func(opts provisioner.CloneOptions) {
		old, err := st.Get(opts.NewVMID)
		require.NoError(t, err)
		require.NoError(t, st.Delete(opts.NewVMID))
		replacement = old
		replacement.CreatedAt = old.CreatedAt.Add(time.Second)
		replacement.Name = "replacement"
		require.NoError(t, st.Insert(replacement))
	}
	m := newTestManager(t, st, p, Config{Capacity: adm, WindowsBootBudget: NewHostBootBudget(2, time.Nanosecond, 0), Profiles: []ProfileSettings{{Name: "p", MemoryMB: 4096, MaxConcurrentRunners: 10}}})
	t.Cleanup(m.Close)
	m.runClone("p", store.PoolKindHot, true, nil, func() {})
	require.False(t, p.submitted)
	current, err := st.Get(replacement.VMID)
	require.NoError(t, err)
	require.Equal(t, replacement, current, "stale clone failure must not clean up the replacement")
}

// Queue a real cold waiter, let its timer expire under a held POST lock,
// then force it to contend with a new warm burst at that same lock.
func TestExhaustedWarmBurstGivesDueColdAnExplicitTurn(t *testing.T) {
	const interval = 40 * time.Millisecond
	b := NewHostBootBudget(2, interval, 0)
	for range 2 {
		require.NoError(t, b.warmAction(t.Context(), "pve1", nil))
	}
	n := b.node("pve1")
	// A clone must not reset an exhausted warm power priority burst.
	require.NoError(t, b.dispatch(t.Context(), "pve1", false, true, nil))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	order := make(chan string, 17)
	done := make(chan error, 17)
	go func() {
		done <- b.paceAction(ctx, "pve1", func(mark func()) error { mark(); order <- "cold"; return nil })
	}()
	require.Eventually(t, func() bool { n.pace.Lock(); defer n.pace.Unlock(); return len(n.coldWaiting) == 1 }, time.Second, time.Millisecond)
	n.pace.Lock()
	for range 16 {
		go func() {
			done <- b.warmAction(ctx, "pve1", func(mark func()) error { mark(); order <- "warm"; return nil })
		}()
	}
	require.Eventually(t, func() bool { return n.warmWaiting.Load() == 16 }, time.Second, time.Millisecond)
	time.Sleep(interval) // cold clock becomes eligible while its POST lock is held
	n.pace.Unlock()
	require.Equal(t, "cold", <-order, "no warm barging after the priority burst is exhausted")
	for range 17 {
		require.NoError(t, <-done)
	}
}

func TestCancelledColdTurnDoesNotStrandWarm(t *testing.T) {
	b := NewHostBootBudget(2, time.Hour, 0)
	for range 2 {
		require.NoError(t, b.warmAction(t.Context(), "pve1", nil))
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- b.paceAction(ctx, "pve1", nil) }()
	n := b.node("pve1")
	require.Eventually(t, func() bool { n.pace.Lock(); defer n.pace.Unlock(); return len(n.coldWaiting) == 1 }, time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	n.pace.Lock()
	require.Empty(t, n.coldWaiting)
	require.Len(t, n.starts.times, 2, "cancelled cold waiter must not charge a slot")
	for i := range n.starts.times {
		n.starts.times[i] = time.Now().Add(-b.interval)
	}
	n.pace.Unlock()
	warmCtx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	require.NoError(t, b.warmAction(warmCtx, "pve1", nil))
}

func TestHostCloneBoundReleasesAfterFailureAndCancellation(t *testing.T) {
	b := NewHostBootBudget(1, time.Nanosecond, 0)
	first, err := b.acquireClone(t.Context(), "pve1")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = b.acquireClone(ctx, "pve1")
	require.ErrorIs(t, err, context.Canceled)
	other, err := b.acquireClone(t.Context(), "pve2")
	require.NoError(t, err)
	other()
	first()
	first()
	st := newTestStore(t)
	adm := &pacedAdmitterStub{fakeAdmitter: newFakeAdmitter(map[string]uint64{"pve1": 32 * gib}), allow: true}
	m := newTestManager(t, st, &fakeProv{cloneErr: context.DeadlineExceeded}, Config{Capacity: adm, WindowsBootBudget: b, LinkedClones: true})
	t.Cleanup(m.Close)
	m.runClone("", store.PoolKindWarm, false, nil, func() {})
	m.wg.Wait()
	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	release, err := b.acquireClone(ctx, "pve1")
	require.NoError(t, err, "failed clone must hand back the host clone slot")
	release()
}
