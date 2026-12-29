package helps

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// device-version parity (replaces the upstream-merge Item3b c3cb0181d tests).
//
// Item3b adopted an account's OWN observed/persisted high-water verbatim even when
// it was below the static floor, and excluded the shared "global" seed bucket. That
// was a workaround for the 2.1.321 floor bump (b4e7dbd2c) swallowing real fleet
// versions. In production a persisted high-water only ratchets up and can be stale:
// APUS-01 persisted 2.1.260 while the real fleet (global high-water) had moved to
// 2.1.319. Production c6c3d3ab1 egresses 2.1.319 for that account; Item3b egressed
// the stale 2.1.260. With the fallback floor restored to the production 2.1.211
// triple, these tests pin the production combination rule:
//
//	ceiling = max(own observation (incl. global seed bucket) || global, persisted)
//	egress  = ceiling if ceiling > floor else floor

// TestResolveClaudeDeviceProfile_StalePersistedYieldsToGlobalHighWater is the
// APUS-01 shape: persisted 2.1.260, fleet global high-water 2.1.319 observed on
// another account, no candidate on this request. Production egresses 2.1.319.
func TestResolveClaudeDeviceProfile_StalePersistedYieldsToGlobalHighWater(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	t.Cleanup(ResetClaudeDeviceProfileCache)
	cfg := &config.Config{}

	// Another (non-farm) account observes the fleet's real 2.1.319 client.
	ResolveClaudeDeviceProfile(nonFarmClaudeAuth("fleet-peer-acct"), "", claudeInboundHeaders("2.1.319"), cfg)

	apus := authWithPersistedHighWater("apus-01-shape", "2.1.260")
	got := ResolveClaudeDeviceProfile(apus, "", nil, cfg)
	if got.VersionString() != "2.1.319" {
		t.Fatalf("stale persisted 2.1.260 + global 2.1.319 egress = %q, want production 2.1.319", got.VersionString())
	}
	if got.UserAgent != "claude-cli/2.1.319 (external, cli)" {
		t.Fatalf("UserAgent = %q, want the global high-water triple", got.UserAgent)
	}
}

// TestResolveClaudeDeviceProfile_PersistedAboveGlobalWins: a persisted high-water
// above the global one still wins (max), exactly as in production.
func TestResolveClaudeDeviceProfile_PersistedAboveGlobalWins(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	t.Cleanup(ResetClaudeDeviceProfileCache)
	cfg := &config.Config{}

	ResolveClaudeDeviceProfile(nonFarmClaudeAuth("fleet-peer-low"), "", claudeInboundHeaders("2.1.250"), cfg)
	acct := authWithPersistedHighWater("persisted-above-global", "2.1.300")
	if got := ResolveClaudeDeviceProfile(acct, "", nil, cfg).VersionString(); got != "2.1.300" {
		t.Fatalf("persisted 2.1.300 vs global 2.1.250 egress = %q, want 2.1.300", got)
	}
}

// TestResolveClaudeDeviceProfile_ZeroObservationUsesProductionFloor: with no
// observation anywhere the account egresses the production fallback triple.
func TestResolveClaudeDeviceProfile_ZeroObservationUsesProductionFloor(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	t.Cleanup(ResetClaudeDeviceProfileCache)

	got := ResolveClaudeDeviceProfile(nonFarmClaudeAuth("zero-obs-acct"), "", nil, &config.Config{})
	if got.VersionString() != "2.1.211" || got.PackageVersion != "0.94.0" || got.RuntimeVersion != "v26.3.0" {
		t.Fatalf("zero-observation triple = %s / %s / %s, want production 2.1.211 / 0.94.0 / v26.3.0", got.VersionString(), got.PackageVersion, got.RuntimeVersion)
	}
}

// TestResolveClaudeDeviceProfile_OperatorBaselineStillFloorsUp: an operator
// claude-header-defaults.user-agent is the authoritative floor; a below-baseline
// observation floors up to it (unchanged production behavior).
func TestResolveClaudeDeviceProfile_OperatorBaselineStillFloorsUp(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	t.Cleanup(ResetClaudeDeviceProfileCache)

	cfg := &config.Config{
		ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
			UserAgent:      "claude-cli/2.1.264 (external, cli)",
			PackageVersion: "0.96.0",
			RuntimeVersion: "v24.5.0",
		},
	}

	auth := nonFarmClaudeAuth("operator-floor-acct")
	ResolveClaudeDeviceProfile(auth, "", claudeInboundHeaders("2.1.260"), cfg)

	got := ResolveClaudeDeviceProfile(auth, "", nil, cfg)
	if got.VersionString() != "2.1.264" {
		t.Fatalf("operator-baseline account egress version = %q, want floor-up to configured baseline 2.1.264", got.VersionString())
	}
}
