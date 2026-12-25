package ccbridge

import (
	"bytes"
	"compress/zlib"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
)

// Desktop echoes the opaque ID when replaying remote compaction. Keep the
// original encrypted_content byte format: older bridges ignore this optional
// extension and can still resume the summary. Never put plaintext in the ID.
const (
	carryPrefix   = "cmp_h1_"
	maxCarryID    = 256 << 10
	maxCarryPlain = 2 << 20
)

// Only groups selected by selectHistory are eligible. The anchor is a digest,
// not the user's message. No credential, user input or reasoning field is added.
type carriedBatch struct {
	Anchor []byte   `json:"a"`
	Rank   int      `json:"r"`
	Raw    string   `json:"m"`
	IDs    []string `json:"i"`
	Tokens int      `json:"n"`
}

func (h historyRequest) carryID(aead cipher.AEAD, summary string, groups []historyGroup) (string, []historyGroup) {
	// Include the signed summary, caller, route, target and session in the
	// associated data. Summary envelopes use nil associated data.
	binding := h.key(summary)
	for len(groups) > 0 {
		parts := make([]carriedBatch, len(groups))
		for i, g := range groups {
			parts[i] = carriedBatch{g.anchor[:], g.rank, g.raw, g.ids, g.tokens}
		}
		raw, err := json.Marshal(parts)
		if err != nil {
			return "", nil
		}
		if len(raw) <= maxCarryPlain {
			var buf bytes.Buffer
			z, err := zlib.NewWriterLevel(&buf, zlib.BestSpeed)
			if err != nil {
				return "", nil
			}
			if _, err = z.Write(raw); err != nil {
				return "", nil
			}
			if err = z.Close(); err != nil {
				return "", nil
			}
			if len(carryPrefix)+base64.RawURLEncoding.EncodedLen(buf.Len()+aead.Overhead()) <= maxCarryID {
				sealed := aead.Seal(nil, nil, buf.Bytes(), binding[:])
				return carryPrefix + base64.RawURLEncoding.EncodeToString(sealed), groups
			}
		}
		// Discard oldest whole batches first, with bounded work even on noise.
		groups = groups[(len(groups)+1)/2:]
	}
	return "", nil
}

func (h historyRequest) loadHistory() []historyGroup {
	if h.store == nil || h.previous == "" {
		return nil
	}
	encoded, attached := strings.CutPrefix(h.carry, carryPrefix)
	if !attached {
		return h.store.get(h.key(h.previous))
	}
	if h.primary == nil || len(h.carry) > maxCarryID || strings.ContainsAny(encoded, "\r\n") {
		return nil
	}
	key := h.key(h.previous + "\x00" + h.carry)
	if cached := h.store.get(key); len(cached) > 0 {
		return cached
	}
	aead, err := h.primary.summaryCipher()
	if err != nil {
		return nil
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(sealed) < aead.Overhead() {
		return nil
	}
	binding := h.key(h.previous)
	packed, err := aead.Open(nil, nil, sealed, binding[:])
	if err != nil {
		return nil
	}
	reader, err := zlib.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxCarryPlain+1))
	if closeErr := reader.Close(); err != nil || closeErr != nil || len(data) > maxCarryPlain {
		return nil
	}
	var parts []carriedBatch
	if json.Unmarshal(data, &parts) != nil || len(parts) == 0 || len(parts) > historyGroups {
		return nil
	}
	groups := make([]historyGroup, 0, len(parts))
	size := 0
	for _, p := range parts {
		size += len(p.Raw)
		if len(p.Anchor) != 32 || p.Rank < 0 || p.Tokens <= 0 || size > historyBytes || len(p.IDs) > 128 {
			return nil
		}
		groups = append(groups, historyGroup{anchor: [32]byte(p.Anchor), rank: p.Rank, raw: p.Raw, ids: p.IDs, tokens: p.Tokens})
	}
	h.store.put(key, groups)
	return groups
}
