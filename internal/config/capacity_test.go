package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/config"
)

// capacityYAML is the homelab shape from the feature's motivating case:
// heterogeneous hardware shapes on one node. The profiles differ in
// cpu/memory only — they share the scaleset's labels, as
// validateProfileLabels requires. `%s` takes the pool.capacity block
// (and anything else) each test wants to append.
const capacityYAML = `
github:
  auth_mode: pat
  pat:
    token: testtoken
  scope:
    org: my-org

scaleset:
  name: homelab
  labels: [self-hosted, linux, proxmox]
  max_concurrent_runners: %s

proxmox:
  endpoint: https://pve.example.com:8006/api2/json
  auth:
    token_id: scaleset@pve!automation
    token_secret: testsecret
  template_vmid: 9000
  vmid_range: { min: 10000, max: 19999 }
  storage:  { disk: local-lvm, snippets: local }
  network:  { bridge: vmbr0 }

nodes:
  strategy: single
  single_node: pve1

pool:
  hot_size: 0
  warm_size: 0
%s

profiles:
  - name: mem-4g
    labels: [self-hosted, linux, proxmox]
    cpu: %s
    memory_mb: %s
  - name: mem-16g
    labels: [self-hosted, linux, proxmox]
    cpu: 8
    memory_mb: 16384
`

// capacityCfg renders capacityYAML. maxConc is spliced verbatim so a
// test can write `0` or omit the value entirely.
func capacityCfg(maxConc, poolExtra, cpu, memoryMB string) []byte {
	y := capacityYAML
	for _, sub := range []string{maxConc, poolExtra, cpu, memoryMB} {
		y = strings.Replace(y, "%s", sub, 1)
	}
	return []byte(y)
}

const capacityOn = `  capacity:
    enabled: true
    reserve_memory_mb: 4096`

// TestCapacity_DisabledByDefault is the back-compat contract: a config
// that has never heard of this feature must load exactly as before.
func TestCapacity_DisabledByDefault(t *testing.T) {
	cfg, err := config.Parse([]byte(validPATYAML))
	require.NoError(t, err)
	require.False(t, cfg.Pool.Capacity.Enabled)
	require.False(t, cfg.Pool.Capacity.EvictIdleForDemand)
	require.Zero(t, cfg.Pool.Capacity.CPUOvercommitRatio,
		"CPU must stay ungated unless the operator asks for it")
}

func TestCapacity_Defaults(t *testing.T) {
	cfg, err := config.Parse(capacityCfg("10", "  capacity:\n    enabled: true", "2", "4096"))
	require.NoError(t, err)
	require.True(t, cfg.Pool.Capacity.Enabled)
	require.Equal(t, 15*time.Second, cfg.Pool.Capacity.RefreshInterval.D())
	require.Equal(t, 2048, cfg.Pool.Capacity.ReserveMemoryMB,
		"a bare `capacity: {enabled: true}` must still withhold host headroom")
	require.Equal(t, config.MemoryModeAllocated, cfg.Pool.Capacity.MemoryMode,
		"admission must default to the historical allocated-memory policy")
}

// TestCapacity_MemoryMode pins the closed enum: the operator can opt in
// to planning against the host's live free RAM, and the overcommit factor
// scales how much of a reservation is withheld there.
func TestCapacity_MemoryMode(t *testing.T) {
	cfg, err := config.Parse(capacityCfg("10",
		capacityOn+"\n    memory_mode: host_available\n    memory_overcommit: 0.5", "2", "4096"))
	require.NoError(t, err)
	require.Equal(t, config.MemoryModeHostAvailable, cfg.Pool.Capacity.MemoryMode)
	require.InDelta(t, 0.5, cfg.Pool.Capacity.MemoryOvercommit, 1e-9)
}

// TestCapacity_ExplicitReserveIsNotOverridden guards the default from
// clobbering an operator who deliberately configured only a fraction.
func TestCapacity_ExplicitReserveIsNotOverridden(t *testing.T) {
	cfg, err := config.Parse(capacityCfg("10",
		"  capacity:\n    enabled: true\n    reserve_memory_fraction: 0.1", "2", "4096"))
	require.NoError(t, err)
	require.Zero(t, cfg.Pool.Capacity.ReserveMemoryMB)
	require.InDelta(t, 0.1, cfg.Pool.Capacity.ReserveMemoryFraction, 1e-9)
}

// TestCapacity_RequiresProfileMemory is the load-time refusal that keeps
// admission honest: a profile inheriting the template's RAM has no
// footprint the orchestrator can reserve against, and guessing would
// silently overcommit the node.
func TestCapacity_RequiresProfileMemory(t *testing.T) {
	_, err := config.Parse(capacityCfg("10", capacityOn, "2", "0"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "memory_mb must be > 0")
	require.Contains(t, err.Error(), "mem-4g", "the error must name the offending profile")
}

// TestCapacity_MemoryOptionalWhenDisabled: the requirement is scoped to
// the feature, so existing profiles keep inheriting the template.
func TestCapacity_MemoryOptionalWhenDisabled(t *testing.T) {
	_, err := config.Parse(capacityCfg("10", "", "2", "0"))
	require.NoError(t, err)
}

// TestCapacity_RequiresAnExplicitProfilesBlock pins the upgrade path.
// A config with no `profiles:` gets one synthesised "default" profile
// that inherits the template's hardware — which capacity admission
// cannot size. Turning the feature on therefore REQUIRES declaring
// profiles with memory_mb, and that must fail at load with a message
// naming the synthesised profile rather than at runtime.
func TestCapacity_RequiresAnExplicitProfilesBlock(t *testing.T) {
	y := strings.Replace(validPATYAML, "  boot_max_attempts: 3",
		"  boot_max_attempts: 3\n  capacity:\n    enabled: true", 1)
	_, err := config.Parse([]byte(y))
	require.Error(t, err)
	require.Contains(t, err.Error(), `profiles[0] "default"`)
	require.Contains(t, err.Error(), "memory_mb must be > 0")
}

// TestCapacity_CPURequiredOnlyWhenGated mirrors the memory rule for the
// opt-in CPU gate.
func TestCapacity_CPURequiredOnlyWhenGated(t *testing.T) {
	ok := capacityOn
	gated := capacityOn + "\n    cpu_overcommit_ratio: 4.0"

	_, err := config.Parse(capacityCfg("10", ok, "0", "4096"))
	require.NoError(t, err, "cpu may be inherited while CPU gating is off")

	_, err = config.Parse(capacityCfg("10", gated, "0", "4096"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "cpu must be > 0")
}

// TestCapacity_MaxConcurrentOptionalOnlyUnderCapacity is the relaxation
// that lets memory be the sole gate — and its guard rail: without
// capacity admission the static cap is the ONLY bound on the fleet, so
// it stays mandatory.
func TestCapacity_MaxConcurrentOptionalOnlyUnderCapacity(t *testing.T) {
	t.Run("permitted with capacity on", func(t *testing.T) {
		cfg, err := config.Parse(capacityCfg("0", capacityOn, "2", "4096"))
		require.NoError(t, err)
		require.Zero(t, cfg.Scalesets[0].MaxConcurrentRunners,
			"zero survives into the resolved config as the unlimited marker")
	})

	t.Run("still required with capacity off", func(t *testing.T) {
		_, err := config.Parse(capacityCfg("0", "", "2", "4096"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "max_concurrent_runners")
	})
}

// TestCapacity_UnlimitedSkipsSizingArithmetic: the hot+warm and schedule
// checks bound sizes against the static cap, so they are vacuous when
// there isn't one — they must not degrade into "hot+warm > 0".
func TestCapacity_UnlimitedSkipsSizingArithmetic(t *testing.T) {
	y := strings.Replace(
		string(capacityCfg("0", capacityOn, "2", "4096")),
		"  hot_size: 0\n  warm_size: 0", "  hot_size: 4\n  warm_size: 4", 1)
	_, err := config.Parse([]byte(y))
	require.NoError(t, err, "non-zero pool sizes must be fine when there is no cap to exceed")
}

// TestCapacity_GlobalMaxStillEnforcedWithStaticCaps: relaxing the cap
// must not quietly disable global_max for configs that still use it.
func TestCapacity_GlobalMaxStillEnforcedWithStaticCaps(t *testing.T) {
	// Both profiles inherit the scaleset's cap of 10, summing to 20.
	_, err := config.Parse(capacityCfg("10", capacityOn+"\n  global_max: 5", "2", "4096"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "global_max")
}

// TestCapacity_GlobalMaxSkippedWhenUnlimited: with no per-profile caps
// to sum there is nothing to compare, so the assertion is skipped rather
// than evaluated against a meaningless partial total.
func TestCapacity_GlobalMaxSkippedWhenUnlimited(t *testing.T) {
	_, err := config.Parse(capacityCfg("0", capacityOn+"\n  global_max: 5", "2", "4096"))
	require.NoError(t, err)
}

func TestCapacity_RejectsOutOfRangeKnobs(t *testing.T) {
	for name, extra := range map[string]string{
		"reserve fraction above 0.9": capacityOn + "\n    reserve_memory_fraction: 0.95",
		"negative reserve":           capacityOn + "\n    reserve_memory_mb: -1",
		"absurd overcommit":          capacityOn + "\n    cpu_overcommit_ratio: 999",
		"zero refresh interval":      capacityOn + "\n    refresh_interval: 0s",
		"memory overcommit above 1":  capacityOn + "\n    memory_mode: host_available\n    memory_overcommit: 1.5",
		"unknown memory mode":        capacityOn + "\n    memory_mode: oversubscribed",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse(capacityCfg("10", extra, "2", "4096"))
			require.Error(t, err)
		})
	}
}

// TestCapacity_UnknownMemoryModeNamesTheField: the closed-enum refusal
// must point the operator at the exact key so a typo is fixable in one
// read of the error.
func TestCapacity_UnknownMemoryModeNamesTheField(t *testing.T) {
	_, err := config.Parse(capacityCfg("10", capacityOn+"\n    memory_mode: oversubscribed", "2", "4096"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "pool.capacity.memory_mode")
	require.Contains(t, err.Error(), `"oversubscribed"`)
}

func TestCapacity_CPUModes(t *testing.T) {
	cfg, err := config.Parse(capacityCfg("10", capacityOn, "2", "4096"))
	require.NoError(t, err)
	require.Equal(t, "allocated", cfg.Pool.Capacity.CPUMode)
	require.InDelta(t, 0.8, cfg.Pool.Capacity.CPUUsageLimit, 1e-9)
	for _, tc := range []struct {
		extra string
		valid bool
	}{
		{"\n    cpu_mode: host_usage\n    cpu_usage_limit: 0.85", true},
		{"\n    cpu_mode: nonsense", false},
		{"\n    cpu_usage_limit: 1.1", false},
		{"\n    cpu_usage_limit: -0.1", false},
	} {
		_, err := config.Parse(capacityCfg("10", capacityOn+tc.extra, "2", "4096"))
		if tc.valid {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
	}
	require.Equal(t, 1, *cfg.Pool.Capacity.CPULaunchVCPUs, "launches are counted at one vCPU by default")

	cfg, err = config.Parse(capacityCfg("10", capacityOn+"\n    cpu_mode: host_usage", "0", "4096"))
	require.NoError(t, err, "host_usage counts launches at cpu_launch_vcpus, so cpu may inherit the template's cores")
	require.Zero(t, cfg.Scalesets[0].Profiles[0].CPUCores)

	_, err = config.Parse(capacityCfg("10", capacityOn+"\n    cpu_mode: host_usage\n    cpu_overcommit_ratio: 4.0", "0", "4096"))
	require.NoError(t, err, "the overcommit ratio is ignored in host_usage, so it cannot demand a cpu")

	cfg, err = config.Parse(capacityCfg("10", capacityOn+"\n    cpu_mode: host_usage\n    cpu_launch_vcpus: 0", "0", "4096"))
	require.NoError(t, err)
	require.Equal(t, 0, *cfg.Pool.Capacity.CPULaunchVCPUs, "an explicit zero is kept, not defaulted")

	_, err = config.Parse(capacityCfg("10", capacityOn+"\n    cpu_mode: host_usage\n    cpu_launch_vcpus: -1", "0", "4096"))
	require.Error(t, err)
}

func TestCapacity_WindowsOnlineSettleIsOptIn(t *testing.T) {
	t.Parallel()
	cfg, err := config.Parse(capacityCfg("10", capacityOn, "2", "4096"))
	require.NoError(t, err)
	require.Zero(t, cfg.Pool.Capacity.WindowsOnlineSettleAfter.D())
	hostMode := capacityOn + "\n    memory_mode: host_available"
	cfg, err = config.Parse(capacityCfg("10", hostMode+"\n    windows_online_settle_after: 2m", "2", "4096"))
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute, cfg.Pool.Capacity.WindowsOnlineSettleAfter.D())
	for _, bad := range []string{
		capacityOn + "\n    windows_online_settle_after: 2m",
		hostMode + "\n    windows_online_settle_after: 29s",
		hostMode + "\n    windows_online_settle_after: 5m",
	} {
		_, err = config.Parse(capacityCfg("10", bad, "2", "4096"))
		require.ErrorContains(t, err, "pool.capacity.windows_online_settle_after")
	}
}

func TestCapacity_FreezeVolume(t *testing.T) {
	t.Parallel()
	const key = "\n    freeze_volume: "
	hostMode := capacityOn + "\n    memory_mode: host_available"
	cfg, err := config.Parse(capacityCfg("10", hostMode+key+`"local:snippets/fleet-freeze"`, "2", "4096"))
	require.NoError(t, err)
	require.Equal(t, "local:snippets/fleet-freeze", cfg.Pool.Capacity.FreezeVolume)
	for _, bad := range []string{
		capacityOn + key + `"local:snippets/fleet-freeze"`,
		hostMode + key + `"/run/fleet-freeze"`,
		hostMode + key + `"local:snippets/../x"`,
		hostMode + "\n    evict_idle_for_demand: true" + key + `"local:snippets/fleet-freeze"`,
	} {
		_, err = config.Parse(capacityCfg("10", bad, "2", "4096"))
		require.ErrorContains(t, err, "pool.capacity.freeze_volume")
	}
}
