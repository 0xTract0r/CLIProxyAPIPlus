package helps

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// TestResolveClaudeDeviceProfile_Item3bRespectsBelowStaticFloorObservation pins the
// Item3b anti-correlation decision: the hardcoded static floor
// (defaultClaudeFingerprintUserAgent, currently claude-cli/2.1.321) is ONLY a
// zero-observation fallback. Once an account has a real observed/persisted
// first-party version — even one BELOW the static floor — the account must egress
// that real version verbatim, never the fabricated floor. Flooring a real 2.1.211
// account up to 2.1.321 would make it claim a version it never sent, itself a
// de-anonymization tell.
//
// Before the fix claudeFallbackBaseline applied the floor as max(floor, observed),
// so a below-floor observation (2.1.211) was overwritten by the 2.1.321 floor. The
// fix applies the real observed high-water verbatim when no operator baseline UA is
// configured, while keeping the floor for the zero-observation account.
func TestResolveClaudeDeviceProfile_Item3bRespectsBelowStaticFloorObservation(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	t.Cleanup(ResetClaudeDeviceProfileCache)

	// No operator-configured claude-header-defaults.user-agent: the baseline floor
	// here is the stale-prone hardcoded static constant, which Item3b makes a
	// zero-observation-only fallback.
	cfg := &config.Config{}

	// Sanity: the static floor is well above the below-floor version this test uses.
	const belowFloorVersion = "2.1.211"
	floorVersion := ResolveClaudeDeviceProfile(nonFarmClaudeAuth("item3b-floor-probe"), "", nil, cfg).VersionString()
	if floorVersion != "2.1.321" {
		t.Fatalf("precondition: zero-observation floor = %q, want static floor 2.1.321", floorVersion)
	}
	if belowFloorVersion >= floorVersion {
		t.Fatalf("precondition: test version %q must be below the static floor %q", belowFloorVersion, floorVersion)
	}

	// Account A observes a real first-party client whose version is below the static
	// floor. The first resolve records the observation (floor-up gate still floors the
	// very-first below-floor candidate up, matching zero-observation semantics).
	auth := nonFarmClaudeAuth("item3b-below-floor-acct")
	ResolveClaudeDeviceProfile(auth, "", claudeInboundHeaders(belowFloorVersion), cfg)

	// A later fallback resolve (no inbound candidate) must now respect the recorded
	// below-floor observed high-water, NOT re-inflate to the 2.1.321 static floor.
	got := ResolveClaudeDeviceProfile(auth, "", nil, cfg)
	if got.VersionString() != belowFloorVersion {
		t.Fatalf("below-floor observed account egress version = %q, want respected observation %q (static floor must not override a real below-floor observation)", got.VersionString(), belowFloorVersion)
	}
	if got.UserAgent != "claude-cli/"+belowFloorVersion+" (external, cli)" {
		t.Fatalf("below-floor observed account UserAgent = %q, want %q", got.UserAgent, "claude-cli/"+belowFloorVersion+" (external, cli)")
	}

	// A separate zero-observation account must still get the 2.1.321 static floor:
	// the floor is preserved as the new-account fallback, only its over-application to
	// below-floor real observations is removed.
	zeroObs := ResolveClaudeDeviceProfile(nonFarmClaudeAuth("item3b-zero-obs-acct"), "", nil, cfg)
	if zeroObs.VersionString() != "2.1.321" {
		t.Fatalf("zero-observation account egress version = %q, want preserved static floor 2.1.321", zeroObs.VersionString())
	}
}

// TestResolveClaudeDeviceProfile_Item3bOperatorBaselineStillFloorsUp locks the
// Item3b carve-out: an operator-configured claude-header-defaults.user-agent is an
// EXPLICIT authoritative floor (the operator asserts the fleet runs at least that
// version), so a below-baseline observation still floors UP to the configured
// baseline — unlike the stale-prone hardcoded static floor. This guards that the
// Item3b "respect observed" change did not weaken the operator-floor unify-to-
// high-water guarantee.
func TestResolveClaudeDeviceProfile_Item3bOperatorBaselineStillFloorsUp(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	t.Cleanup(ResetClaudeDeviceProfileCache)

	cfg := &config.Config{
		ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
			UserAgent:      "claude-cli/2.1.264 (external, cli)",
			PackageVersion: "0.96.0",
			RuntimeVersion: "v24.5.0",
		},
	}

	auth := nonFarmClaudeAuth("item3b-operator-floor-acct")
	// Observe a client below the operator baseline (2.1.260 < configured 2.1.264).
	ResolveClaudeDeviceProfile(auth, "", claudeInboundHeaders("2.1.260"), cfg)

	got := ResolveClaudeDeviceProfile(auth, "", nil, cfg)
	if got.VersionString() != "2.1.264" {
		t.Fatalf("operator-baseline account egress version = %q, want floor-up to configured baseline 2.1.264 (operator floor stays authoritative)", got.VersionString())
	}
}
