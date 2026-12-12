package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestV8SavePreservesForkProductionRootSections guards against a comment-preserving
// v8 save silently dropping fork-only production root sections. The adaptive
// account-scheduling / warm-up subsystem, farm device-telemetry auto-enroll, the
// quota-snapshot refresher, the managed-header online-refresh profile, and the
// cyber-policy alert side channel all live at the document root in the v8 layout
// and are NOT remapped through v8Paths. Before they were registered in
// v8AllowedRoots, a v8 save routed them through commentUnknownV8Sections and
// commented them out — silently losing live warm-up / anti-correlation settings
// from a production config on the very next save.
func TestV8SavePreservesForkProductionRootSections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	// A v8-layout document (config-version + server mark it as v8) carrying every
	// fork production root with an explicit, non-default ACTIVE value.
	raw := `config-version: 8
server:
  port: 8317
account-scheduling:
  rate-scale: 2
farm-auto-enroll: false
quota-snapshot-refresh:
  enabled: false
managed-header-profile:
  cache-ttl-seconds: 7200
cyber-policy-alert:
  webhook-url: https://alert.example/cyber
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("load fork-root v8 config: %v", err)
	}
	// Plain save: the file is already v8, so the save path detects it and runs the
	// same comment-preserving migration that a management API write would.
	if err = SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatalf("save fork-root v8 config: %v", err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateV8Config(saved); err != nil {
		t.Fatalf("saved fork-root config is not valid v8: %v\n%s", err, saved)
	}

	forkRoots := []string{
		"account-scheduling",
		"farm-auto-enroll",
		"quota-snapshot-refresh",
		"managed-header-profile",
		"cyber-policy-alert",
	}
	var doc yaml.Node
	if err = yaml.Unmarshal(saved, &doc); err != nil {
		t.Fatal(err)
	}
	for _, section := range forkRoots {
		// Must never be archived as a "# <section>:" comment block ...
		if strings.Contains(string(saved), "# "+section+":") {
			t.Fatalf("fork production section %q was commented out (silently dropped) on v8 save:\n%s", section, saved)
		}
		// ... and must still be a live key at the document root.
		if yamlPath(doc.Content[0], section) == nil {
			t.Fatalf("fork production section %q missing from the document root after v8 save:\n%s", section, saved)
		}
	}

	// Reload and confirm the active values round-tripped rather than reverting to
	// the subsystem defaults a dropped section would have fallen back to.
	reloaded, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("reload saved fork-root config: %v", err)
	}
	if reloaded.AccountScheduling.RateScale != 2 {
		t.Fatalf("account-scheduling.rate-scale = %v after round-trip, want 2 (default is 1.0)", reloaded.AccountScheduling.RateScale)
	}
	if reloaded.FarmAutoEnroll == nil || *reloaded.FarmAutoEnroll {
		t.Fatalf("farm-auto-enroll = %v after round-trip, want non-nil false (default is enabled)", reloaded.FarmAutoEnroll)
	}
	if reloaded.QuotaSnapshotRefresh.Enabled == nil || *reloaded.QuotaSnapshotRefresh.Enabled {
		t.Fatalf("quota-snapshot-refresh.enabled = %v after round-trip, want non-nil false (default is enabled)", reloaded.QuotaSnapshotRefresh.Enabled)
	}
	if reloaded.ManagedHeaderProfile.CacheTTLSeconds != 7200 {
		t.Fatalf("managed-header-profile.cache-ttl-seconds = %d after round-trip, want 7200 (default is 21600)", reloaded.ManagedHeaderProfile.CacheTTLSeconds)
	}
	if reloaded.CyberPolicyAlert.WebhookURL != "https://alert.example/cyber" {
		t.Fatalf("cyber-policy-alert.webhook-url = %q after round-trip, want https://alert.example/cyber", reloaded.CyberPolicyAlert.WebhookURL)
	}

	// The legacy-only / genuinely unknown path must stay intact: an unknown root is
	// still archived as a comment, so the whitelist did not weaken unknown handling.
	unknownRaw := raw + "forgotten-fork-setting:\n  items: [a, b]\n"
	migrated, _, err := NormalizeConfigLayout([]byte(unknownRaw), true)
	if err != nil {
		t.Fatalf("migrate config with an unknown root: %v", err)
	}
	if !strings.Contains(string(migrated), "# forgotten-fork-setting:") {
		t.Fatalf("a genuinely unknown root must still be commented out, got:\n%s", migrated)
	}
	for _, section := range forkRoots {
		if strings.Contains(string(migrated), "# "+section+":") {
			t.Fatalf("fork production section %q wrongly commented alongside the unknown root:\n%s", section, migrated)
		}
	}
}
