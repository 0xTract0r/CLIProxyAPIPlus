package cliproxy

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// TestSeedClaudeObservedHighWaterFromLoadedAuths_WarmsGlobalFallbackAcrossRestart
// is the Phase B startup-aggregation regression. After a (re)start the in-memory
// device-profile observation map is empty, but every account's persisted
// claude_device_high_water triple survives on disk in auth.Metadata. The startup
// pass must aggregate those persisted triples into the global observed high-water so
// a brand-new zero-observation account inherits this deployment's real current
// version from the very first request, instead of collapsing to the hardcoded floor.
func TestSeedClaudeObservedHighWaterFromLoadedAuths_WarmsGlobalFallbackAcrossRestart(t *testing.T) {
	helps.ResetClaudeDeviceProfileCache()
	t.Cleanup(helps.ResetClaudeDeviceProfileCache)

	// A real current-generation version, comfortably ABOVE the no-candidate
	// fallback floor. The claude device version is part of the outbound
	// fingerprint, so the high-water is strictly only-up: it never claims a version
	// lower than one a real client here has actually sent. A zero-observation
	// account falls back to the production c6c3d3ab1 2.1.211 triple
	// (claudeNoCandidateFallback*, b02ba846f); the separate 2.1.321 native-client
	// DETECTION floor plays no part in the outbound fallback. To genuinely
	// demonstrate that startup seeding WARMS the global fallback the seed must be
	// strictly above the fallback floor; a value below it would be correctly
	// refused by the only-up high-water and prove nothing about warming. 2.1.400 is
	// above the fallback floor and well under the 4.0.0 sanity ceiling.
	const persistedVersion = "2.1.400"

	service := &Service{
		cfg:         &config.Config{},
		coreManager: coreauth.NewManager(nil, nil, nil),
	}

	authID := "claude-restart-highwater-auth"
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authID) })

	if _, err := service.coreManager.Register(context.Background(), &coreauth.Auth{
		ID:       authID,
		Provider: "claude",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			coreauth.ClaudeDeviceHighWaterMetadataKey: map[string]string{
				"user_agent":      "claude-cli/" + persistedVersion + " (external, cli)",
				"version":         persistedVersion,
				"package_version": "0.95.0",
				"runtime_version": "v26.5.0",
				"os":              "MacOS",
				"arch":            "arm64",
				"source":          "observed",
			},
		},
	}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	// Simulate a fresh process: clear the in-memory observation map that would
	// normally be empty right after a restart, while the auth still carries the
	// persisted triple.
	helps.ResetClaudeDeviceProfileCache()

	// Precondition: before the startup seed, a brand-new zero-observation account
	// falls back to the no-candidate fallback floor (there is no live/global
	// observation yet). The expected value is parsed from the exported fallback
	// User-Agent, not from the detection floor.
	fallbackFloor, okFloor := helps.ClaudeVersionFromUserAgent(helps.DefaultClaudeFingerprintUserAgent(nil))
	if !okFloor {
		t.Fatalf("fallback floor User-Agent %q does not parse", helps.DefaultClaudeFingerprintUserAgent(nil))
	}
	// Production c6c3d3ab1 literal: a zero-observation account egresses 2.1.211.
	if fallbackFloor != "2.1.211" {
		t.Fatalf("fallback floor version = %q, want production c6c3d3ab1 2.1.211", fallbackFloor)
	}
	if got := helps.DefaultClaudeVersion(nil); got != fallbackFloor {
		t.Fatalf("DefaultClaudeVersion(nil) = %q, want fallback floor %q (outbound billing fallback must pair with the outbound UA fallback)", got, fallbackFloor)
	}
	before := helps.ResolveClaudeDeviceProfile(
		&coreauth.Auth{ProxyURL: "direct", ID: "claude-zero-obs-before", Provider: "claude"},
		"", nil, &config.Config{},
	)
	if got := before.VersionString(); got != fallbackFloor {
		t.Fatalf("precondition zero-observation version = %q, want fallback floor %q (map must be cold before seed)", got, fallbackFloor)
	}

	// Startup aggregation over all loaded accounts.
	service.seedClaudeObservedHighWaterFromLoadedAuths()

	// After the seed, a brand-new zero-observation account inherits the persisted
	// current version as its fallback ceiling, not the hardcoded floor.
	after := helps.ResolveClaudeDeviceProfile(
		&coreauth.Auth{ProxyURL: "direct", ID: "claude-zero-obs-after", Provider: "claude"},
		"", nil, &config.Config{},
	)
	if got := after.VersionString(); got != persistedVersion {
		t.Fatalf("post-seed zero-observation version = %q, want persisted current version %q (startup seed must warm the global fallback across restart)", got, persistedVersion)
	}
	// Monotonic only-up warming proof (not a floor coincidence): the seed is
	// strictly above the hardcoded floor, so the fallback moving from the floor
	// (before) up to the persisted version (after) is exactly the upward warm this
	// test demonstrates — never a lowering, never a no-op that merely happens to
	// equal the floor. If a future floor bump ever reaches or passes this seed, the
	// after-assertion above would silently go vacuous; this guard fails loudly
	// instead so the warming path stays genuinely exercised.
	if after.VersionString() == fallbackFloor {
		t.Fatalf("post-seed version == fallback floor %q: seed %q must stay strictly above the floor to prove warming (did the floor move up to/past the seed?)", fallbackFloor, persistedVersion)
	}
	// The whole triple is inherited atomically from the same persisted observation,
	// never spliced with stale baseline constants.
	if after.PackageVersion != "0.95.0" || after.RuntimeVersion != "v26.5.0" {
		t.Fatalf("post-seed triple = %s/%s/%s, want atomic persisted triple (pkg 0.95.0 / runtime v26.5.0)", after.UserAgent, after.PackageVersion, after.RuntimeVersion)
	}
}
