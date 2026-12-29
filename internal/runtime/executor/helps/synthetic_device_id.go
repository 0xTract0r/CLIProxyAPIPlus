package helps

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// syntheticDeviceSaltFileName is the file under the auth directory that holds the
// per-server random salt used to derive synthetic device IDs. The salt makes the
// derivation deterministic per server while preventing anyone from reversing a
// synthetic device_id back to the real account scope key.
const syntheticDeviceSaltFileName = ".synthetic-device-salt"

var (
	syntheticDeviceSaltMu   sync.Mutex
	syntheticDeviceSaltVal  []byte
	syntheticDeviceSaltDir  string
	syntheticProcessSalt    []byte
	syntheticProcessSaltSet sync.Once
)

// serverSyntheticDeviceSalt returns a stable per-server secret salt.
//
// Resolution order:
//  1. A persisted random salt file under authDir (created on first use). This keeps
//     the salt stable across process restarts so a given account always derives the
//     same synthetic device_id.
//  2. A process-lifetime random salt when authDir is empty or not writable. This is
//     still stable within a process, so device IDs stay consistent across requests;
//     it only changes if the server restarts without a persisted salt.
//
// The returned salt is never exposed to clients or upstream; only its SHA-256
// derivation with the account scope key leaves the process.
func serverSyntheticDeviceSalt(authDir string) []byte {
	authDir = strings.TrimSpace(authDir)
	if authDir != "" {
		syntheticDeviceSaltMu.Lock()
		defer syntheticDeviceSaltMu.Unlock()
		if syntheticDeviceSaltVal != nil && syntheticDeviceSaltDir == authDir {
			return syntheticDeviceSaltVal
		}
		if salt, ok := loadOrCreateSyntheticDeviceSalt(authDir); ok {
			syntheticDeviceSaltVal = salt
			syntheticDeviceSaltDir = authDir
			return salt
		}
	}
	return processSyntheticDeviceSalt()
}

func processSyntheticDeviceSalt() []byte {
	syntheticProcessSaltSet.Do(func() {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			// rand.Read should not fail; fall back to a fixed sentinel so the
			// process keeps working deterministically rather than panicking.
			for i := range buf {
				buf[i] = 0x5a
			}
		}
		syntheticProcessSalt = buf
	})
	return syntheticProcessSalt
}

// loadOrCreateSyntheticDeviceSalt reads the persisted salt, creating it on first
// use. It returns false when the salt cannot be read or written, so the caller can
// fall back to a process-lifetime salt.
func loadOrCreateSyntheticDeviceSalt(authDir string) ([]byte, bool) {
	path := filepath.Join(authDir, syntheticDeviceSaltFileName)
	if data, err := os.ReadFile(path); err == nil {
		decoded := decodeSyntheticDeviceSalt(data)
		if len(decoded) >= 16 {
			return decoded, true
		}
	}

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, false
	}
	encoded := []byte(hex.EncodeToString(buf) + "\n")
	// Best-effort persistence; if the directory is read-only the process salt is used.
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		return nil, false
	}
	return buf, true
}

func decodeSyntheticDeviceSalt(data []byte) []byte {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	if decoded, err := hex.DecodeString(trimmed); err == nil && len(decoded) > 0 {
		return decoded
	}
	// Tolerate a raw (non-hex) salt file as opaque bytes.
	return []byte(trimmed)
}

// SyntheticDeviceID derives a per-account synthetic device_id from the server salt
// and the account scope key (shared with the device profile cache via
// ClaudeAccountScopeKey). The result is a 64-char hex string that is:
//   - stable for a given upstream account across requests, apiKeys and restarts
//     (when the salt is persisted),
//   - different between distinct upstream accounts,
//   - opaque and free of PII, and not reversible to the real device.
func SyntheticDeviceID(authDir string, auth *cliproxyauth.Auth, apiKey string) string {
	if override := explicitClaudeDeviceID(auth); override != "" {
		return override
	}
	salt := serverSyntheticDeviceSalt(authDir)
	scopeKey := ClaudeAccountScopeKey(auth, apiKey)
	h := sha256.New()
	h.Write(salt)
	h.Write([]byte("\x00"))
	h.Write([]byte(scopeKey))
	return hex.EncodeToString(h.Sum(nil))
}

// explicitClaudeDeviceID returns the operator-configured device_id override
// for auth, if one is persisted and valid. It reads Auth.Attributes rather
// than Auth.Metadata because cliproxyauth.ApplyRuntimeFieldsFromMetadata
// mirrors auth.Metadata[cliproxyauth.ClaudeDeviceIDMetadataKey] there on
// every store load (the same hydration mechanism used for proxy_url), and the
// management API's in-memory patch path keeps Attributes in sync immediately
// too. Returns "" when no valid override is set, so callers fall back to the
// synthetic derivation. Both InjectAccountDeviceID and
// InjectAccountDeviceIDWithOptions derive their device_id via
// SyntheticDeviceID, so this short-circuit covers all three entry points.
func explicitClaudeDeviceID(auth *cliproxyauth.Auth) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	value := strings.TrimSpace(auth.Attributes[cliproxyauth.ClaudeDeviceIDAttributeKey])
	if !cliproxyauth.IsValidClaudeDeviceID(value) {
		return ""
	}
	return value
}

// InjectAccountDeviceID rewrites only the device_id inside metadata.user_id with a
// per-account synthetic value, fabricating a synthetic value when the field is
// missing. It is equivalent to InjectAccountDeviceIDWithOptions with
// fabricateIfMissing=true and is kept for the main messages path.
func InjectAccountDeviceID(payload []byte, authDir string, auth *cliproxyauth.Auth, apiKey string) []byte {
	return InjectAccountDeviceIDWithOptions(payload, authDir, auth, apiKey, true)
}

// buildSyntheticUserID serializes the synthetic metadata.user_id payload as compact
// JSON text. Anthropic validates metadata.user_id as an opaque string, so this JSON
// text is what gets stored *as a string value* (not as a nested object).
func buildSyntheticUserID(deviceID, accountUUID, sessionID string) string {
	inner, err := sjson.Set("{}", "device_id", deviceID)
	if err != nil {
		return ""
	}
	inner, err = sjson.Set(inner, "account_uuid", accountUUID)
	if err != nil {
		return ""
	}
	inner, err = sjson.Set(inner, "session_id", sessionID)
	if err != nil {
		return ""
	}
	return inner
}

// InjectAccountDeviceIDWithOptions rewrites only the device_id inside
// metadata.user_id with a per-account synthetic value, while preserving the exact
// wire shape Claude Code sends. Crucially, metadata.user_id is a JSON *string* whose
// content happens to be JSON text:
//
//	"metadata":{"user_id":"{\"device_id\":\"<64hex>\",\"account_uuid\":\"\",\"session_id\":\"<uuid>\"}"}
//
// Anthropic validates metadata.user_id as an opaque string ("Input should be a valid
// string"); emitting it as a nested JSON object gets the whole /v1/messages request
// rejected with a 400. The value is therefore always written back as a string.
//
// Behavior:
//   - metadata.user_id is a string whose content is JSON: parse the inner JSON,
//     replace device_id only, keep account_uuid and session_id (the client's
//     per-session value) untouched, and re-serialize as a JSON string value.
//   - metadata.user_id is any other value (e.g. the legacy flat string, or an
//     unexpected object): replace it with a synthetic JSON string carrying a fresh
//     session_id.
//   - metadata.user_id is missing: behavior depends on fabricateIfMissing.
//     When true, a synthetic JSON string is created (main messages path). When
//     false, the payload is left untouched so we never add a field the real client
//     did not send (count_tokens path: real claude-cli count_tokens fingerprint is
//     unknown, so do not emit an extra metadata.user_id that could be used to detect
//     us).
//   - Any failure to mutate the payload is a safe no-op: the original payload is
//     returned unchanged so the request is never rejected with a 400. The caller
//     therefore always passes through valid bodies.
func InjectAccountDeviceIDWithOptions(payload []byte, authDir string, auth *cliproxyauth.Auth, apiKey string, fabricateIfMissing bool) []byte {
	if !gjson.ValidBytes(payload) {
		// Do not attempt to rewrite an unparseable body; pass it through.
		return payload
	}

	deviceID := SyntheticDeviceID(authDir, auth, apiKey)

	userID := gjson.GetBytes(payload, "metadata.user_id")
	if userID.Exists() && userID.Type == gjson.String {
		// The wire value is a string. Its content is expected to be JSON text such
		// as {"device_id":...,"account_uuid":...,"session_id":...}. Parse the inner
		// JSON, swap device_id only, then write the re-serialized JSON back as a
		// string value (sjson.SetBytes with a string quotes/escapes it).
		inner := userID.String()
		if gjson.Valid(inner) && gjson.Get(inner, "device_id").Exists() {
			rewritten, err := sjson.Set(inner, "device_id", deviceID)
			if err != nil {
				return payload
			}
			updated, errSet := sjson.SetBytes(payload, "metadata.user_id", rewritten)
			if errSet != nil {
				return payload
			}
			return updated
		}
		// A string that is not the expected JSON shape (legacy flat string): fall
		// through to replace it wholesale with a synthetic JSON string.
	}

	// metadata.user_id is missing or not a parseable JSON string.
	if !userID.Exists() && !fabricateIfMissing {
		// Do not fabricate metadata.user_id: passing through keeps our request
		// shape identical to a real client that omitted the field.
		return payload
	}

	// Missing metadata.user_id (when fabrication is allowed) or an unexpected value
	// (legacy flat string / object): set a synthetic JSON string. account_uuid stays
	// empty per the device-id design; the session_id is taken from the stable
	// per-apiKey cache (CachedSessionID), NOT a fresh random UUID, so a fabricated
	// body session matches the X-Claude-Code-Session-Id header this request emits
	// (the header path resolves the same cached session). A fresh random here diverged
	// from the header session — the two-sessions anti-correlation tell a real
	// claude-code client never produces (its body user_id session and header session
	// are identical). An unexpected-object/legacy value had no reusable session, and an
	// empty apiKey falls back to a random UUID inside CachedSessionID.
	synthetic := buildSyntheticUserID(deviceID, "", CachedSessionID(apiKey))
	if synthetic == "" {
		return payload
	}
	updated, err := sjson.SetBytes(payload, "metadata.user_id", synthetic)
	if err != nil {
		return payload
	}
	return updated
}

// ApplyClaudeOAuthDeviceIdentityDoc applies the production (c6c3d3ab1) device
// identity rule to a real Claude OAuth subscription request and pins the
// credential device pool to the same value.
//
// fork(anticorr) farm-device-id parity: production never had a per-credential
// random device pool for OAuth accounts. Its applyCloaking called
// helps.InjectAccountDeviceID unconditionally, so the outbound device_id was
// SyntheticDeviceID: the farm container claude_device_id when present, otherwise
// the salted per-account derivation. The v8 upstream pool path
// (EnsureDeviceIDPoolFor/SelectDeviceID) instead filled claude_device_ids with a
// RANDOM value, never read claude_device_id, required an account_uuid fetched
// from /api/oauth/profile, and rebuilt metadata.user_id in a fixed
// device/account/session order with the CPA-owned account and session — a
// different identity from both production and the container's telemetry userID.
//
// This keeps the upstream pool storage (claude_device_ids) but makes its single
// value the production device ID, so the persisted pool can never diverge from
// what egresses, and the metadata.user_id edit is production's byte-for-byte:
//   - a JSON-string user_id carrying device_id: only device_id is replaced
//     (sjson in place), so account_uuid, session_id, order and extras pass
//     through unchanged;
//   - a missing, flat-string or device_id-less user_id: synthesized as
//     {"device_id":X,"account_uuid":"","session_id":<UUID>}.
//
// The synthesized session is sessionID — the request's authoritative
// agent-conversation UUID that the same request also emits as
// X-Claude-Code-Session-Id — falling back to a fresh random UUID when empty.
// Production used a fresh uuid.New() here; both are UUIDs that never carry an
// unconfirmed caller's session value, and reusing sessionID keeps the body and
// header sessions identical (the two-sessions tell fixed by fork 5320b8610).
//
// No account UUID is required. The only error is a request-scoped 400 for a
// malformed/duplicate metadata container (kept from v8 so an ambiguous body is
// never silently rewritten).
func ApplyClaudeOAuthDeviceIdentityDoc(doc *ojson.Doc, authDir string, auth *cliproxyauth.Auth, apiKey, sessionID string) (string, error) {
	if doc == nil {
		return "", fmt.Errorf("apply Claude OAuth device identity: doc is nil")
	}
	if auth == nil {
		return "", fmt.Errorf("apply Claude OAuth device identity: auth is nil")
	}
	if errMetadata := validateClaudeDocMetadataRoot(doc); errMetadata != nil {
		return "", newClaudeCredentialMetadataRequestError(fmt.Errorf("apply Claude OAuth device identity: %w", errMetadata))
	}
	if metadataNode := doc.Get("metadata"); metadataNode.Exists() && metadataNode.IsObject() {
		if _, _, errUserID := uniqueClaudeJSONObjectMember([]byte(metadataNode.Raw), "user_id"); errUserID != nil {
			return "", newClaudeCredentialMetadataRequestError(fmt.Errorf("apply Claude OAuth device identity: metadata: %w", errUserID))
		}
	}

	deviceID := ClaudeOAuthDeviceID(authDir, auth, apiKey)
	PinClaudeOAuthDevicePool(auth, deviceID)

	userID := doc.Get("metadata.user_id")
	if userID.Exists() && userID.Type == ojson.String {
		inner := userID.String()
		if gjson.Valid(inner) && gjson.Get(inner, "device_id").Exists() {
			rewritten, errRewrite := sjson.Set(inner, "device_id", deviceID)
			if errRewrite != nil {
				return "", newClaudeCredentialMetadataRequestError(fmt.Errorf("apply Claude OAuth device identity: %w", errRewrite))
			}
			if errSet := doc.Set("metadata.user_id", rewritten); errSet != nil {
				return "", newClaudeCredentialMetadataRequestError(fmt.Errorf("set Claude OAuth device identity: %w", errSet))
			}
			return deviceID, nil
		}
	}
	// Production InjectAccountDeviceIDWithOptions(fabricate=true) fallback shape.
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		sessionID = uuid.New().String()
	}
	synthetic := buildSyntheticUserID(deviceID, "", sessionID)
	if synthetic == "" {
		return "", fmt.Errorf("apply Claude OAuth device identity: build synthetic user_id")
	}
	if errSet := doc.Set("metadata.user_id", synthetic); errSet != nil {
		return "", newClaudeCredentialMetadataRequestError(fmt.Errorf("set Claude OAuth device identity: %w", errSet))
	}
	return deviceID, nil
}

// ClaudeOAuthDeviceID returns the production device ID for a real Claude OAuth
// credential: the valid container claude_device_id, otherwise the salted
// SyntheticDeviceID derivation. It never returns a random value.
func ClaudeOAuthDeviceID(authDir string, auth *cliproxyauth.Auth, apiKey string) string {
	return SyntheticDeviceID(authDir, auth, apiKey)
}

// ClaudeOAuthDevicePoolPinned reports whether the credential's stored
// claude_device_ids pool is exactly [deviceID].
func ClaudeOAuthDevicePoolPinned(auth *cliproxyauth.Auth, deviceID string) bool {
	if auth == nil {
		return false
	}
	raw := claudeauth.ReadDeviceIDPool(&auth.Metadata)
	if !claudeauth.HasCanonicalDeviceIDPool(raw) {
		return false
	}
	pool := claudeauth.NormalizeDeviceIDPool(raw)
	return len(pool) == 1 && pool[0] == deviceID
}

// PinClaudeOAuthDevicePool stores [deviceID] as the credential device pool when
// it differs, correcting a random value written by the earlier v8 pool path. It
// is a no-op for an invalid deviceID or an already-pinned pool.
func PinClaudeOAuthDevicePool(auth *cliproxyauth.Auth, deviceID string) bool {
	if auth == nil || !claudeauth.ValidDeviceID(deviceID) || ClaudeOAuthDevicePoolPinned(auth, deviceID) {
		return false
	}
	claudeauth.StoreDeviceIDPool(&auth.Metadata, []string{deviceID})
	return true
}

// InjectAccountDeviceIDDoc is the ojson.Doc-native equivalent of
// InjectAccountDeviceIDWithOptions. The executor cloaking path already carries a
// parsed ojson.Doc, so this variant rewrites device_id in place without a
// []byte round-trip on every serving request. It upholds the same contract: only
// the device_id inside metadata.user_id is rewritten, metadata.user_id stays a
// JSON *string* whose content is JSON (an object form 400s at Anthropic), and any
// mutation failure is a safe no-op so a request is never rejected. See
// InjectAccountDeviceIDWithOptions for the full behavior rationale.
//
// It returns whether it wrote metadata.user_id, so a caller that short-circuits on
// a non-cloak path (the []byte applyCloaking wrapper returns the original payload
// unless the doc changed) can report the mutation and emit the rewritten body.
func InjectAccountDeviceIDDoc(doc *ojson.Doc, authDir string, auth *cliproxyauth.Auth, apiKey string, fabricateIfMissing bool) bool {
	if doc == nil {
		return false
	}

	deviceID := SyntheticDeviceID(authDir, auth, apiKey)

	userID := doc.Get("metadata.user_id")
	if userID.Exists() && userID.Type == ojson.String {
		// The wire value is a string whose content is expected to be JSON text such
		// as {"device_id":...,"account_uuid":...,"session_id":...}. Parse the inner
		// JSON, swap device_id only, then write the re-serialized JSON back as a
		// string value (doc.Set with a Go string quotes/escapes it).
		inner := userID.String()
		if gjson.Valid(inner) && gjson.Get(inner, "device_id").Exists() {
			rewritten, err := sjson.Set(inner, "device_id", deviceID)
			if err != nil {
				return false
			}
			return doc.Set("metadata.user_id", rewritten) == nil
		}
		// A string that is not the expected JSON shape (legacy flat string): fall
		// through to replace it wholesale with a synthetic JSON string.
	}

	// metadata.user_id is missing or not a parseable JSON string.
	if !userID.Exists() && !fabricateIfMissing {
		// Do not fabricate metadata.user_id: passing through keeps our request shape
		// identical to a real client that omitted the field.
		return false
	}

	// Fabricate a synthetic metadata.user_id. The session_id comes from the stable
	// per-apiKey cache (CachedSessionID), not a fresh random UUID, so this fabricated
	// body session matches the X-Claude-Code-Session-Id header the same request emits
	// (the header path resolves the identical cached session). A fresh random UUID here
	// produced a body session that never matched the header session — the two-sessions
	// anti-correlation tell real claude-code never emits. injectFakeUserIDDoc runs after
	// this and preserves an existing valid user_id, so fabricating the right session
	// here is what actually egresses. An empty apiKey falls back to a random UUID inside
	// CachedSessionID.
	synthetic := buildSyntheticUserID(deviceID, "", CachedSessionID(apiKey))
	if synthetic == "" {
		return false
	}
	return doc.Set("metadata.user_id", synthetic) == nil
}
