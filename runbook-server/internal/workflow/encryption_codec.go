package workflow

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	commonv1 "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
)

// encryptedEncoding tags payloads that this codec has encrypted. Payloads
// without this encoding are passed through untouched on Decode, so workflow
// history written before encryption was enabled remains readable.
const encryptedEncoding = "binary/encrypted"

// metadataKeyID names the payload metadata entry that records which key sealed
// the payload, enabling key rotation. Payloads written before rotation support
// (or by a legacy single-key config) carry no such entry and resolve to the
// legacy key registered under the empty-string id.
const metadataKeyID = "key-id"

// legacyKeyID is the map slot for the single, unversioned key. Payloads with no
// key-id metadata decrypt against this slot, and new writes omit the key-id
// header when it is primary so their on-the-wire format stays identical to the
// pre-rotation codec.
const legacyKeyID = ""

// EncryptionCodec encrypts every Temporal payload with AES-GCM before it
// leaves the process and decrypts it on the way back in. This keeps resolved
// secret values (and all other payload data) out of Temporal's persisted
// event history, the Temporal Web UI, and tctl output.
//
// It holds every key that may still appear in history (keyed by id) and one
// primary id used for new writes, so a key can be rotated by promoting a new
// primary while old keys keep decrypting existing executions — no re-encryption
// or migration needed. Retire an old key only once its executions have aged out
// of retention and temporal_payload_decoded shows no more decodes under its id.
type EncryptionCodec struct {
	// keys maps a key id to the keys tried for it, in order. Only the legacy
	// slot ever holds more than one: the current legacy key, then the previous
	// one, because payloads sealed under either carry no key-id.
	keys      map[string][]cipher.AEAD
	primaryID string
	decoded   metric.Int64Counter
}

const codecMeterName = "nudgebee/runbook/workflow"

// NewEncryptionCodec creates a codec that encrypts payloads with AES-GCM.
//
// keys maps a key id to a raw AES key (16, 24, or 32 bytes). The legacy,
// unversioned key — the same one used by common.Encrypt — is registered under
// the empty-string id so payloads written without a key-id header still
// decrypt. legacyPrevious, when non-nil, is a second key for that legacy slot
// (common.Decrypt's previous key): payloads without a key-id that the legacy
// key can't open are tried against it. It never seals. primaryID selects which
// key seals new writes and must be present in keys. When primaryID is the
// legacy (empty) id, encoded payloads carry no key-id header, matching the
// pre-rotation wire format.
func NewEncryptionCodec(keys map[string][]byte, primaryID string, legacyPrevious []byte) (*EncryptionCodec, error) {
	if len(keys) == 0 {
		return nil, fmt.Errorf("encryption codec: no keys provided")
	}
	if _, ok := keys[primaryID]; !ok {
		return nil, fmt.Errorf("encryption codec: primary key id %q not present in keys", primaryID)
	}
	if legacyPrevious != nil {
		if _, ok := keys[legacyKeyID]; !ok {
			return nil, fmt.Errorf("encryption codec: a previous legacy key needs a legacy key")
		}
	}

	aeads := make(map[string][]cipher.AEAD, len(keys))
	for id, key := range keys {
		aead, err := newAEAD(id, key)
		if err != nil {
			return nil, err
		}
		aeads[id] = []cipher.AEAD{aead}
	}
	if legacyPrevious != nil {
		aead, err := newAEAD("previous legacy", legacyPrevious)
		if err != nil {
			return nil, err
		}
		aeads[legacyKeyID] = append(aeads[legacyKeyID], aead)
	}

	decoded, err := otel.Meter(codecMeterName).Int64Counter("temporal_payload_decoded",
		metric.WithDescription("Temporal payloads decrypted, by the key id they were sealed under (empty = legacy, no key-id)"))
	if err != nil {
		slog.Warn("encryption codec: could not create temporal_payload_decoded metric", "error", err)
	}
	return &EncryptionCodec{keys: aeads, primaryID: primaryID, decoded: decoded}, nil
}

func newAEAD(id string, key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("encryption codec: invalid key %q: %w", id, err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("encryption codec: gcm init for key %q: %w", id, err)
	}
	return aead, nil
}

func (c *EncryptionCodec) Encode(payloads []*commonv1.Payload) ([]*commonv1.Payload, error) {
	aead := c.keys[c.primaryID][0]
	result := make([]*commonv1.Payload, len(payloads))
	for i, p := range payloads {
		// Marshal the whole payload (metadata + data) so the inner encoding is
		// fully restored on decode and is itself hidden from Temporal tooling.
		plaintext, err := p.Marshal()
		if err != nil {
			return nil, fmt.Errorf("encryption codec: marshal payload: %w", err)
		}

		nonce := make([]byte, aead.NonceSize())
		if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
			return nil, fmt.Errorf("encryption codec: nonce: %w", err)
		}
		// Seal prepends the nonce and appends the GCM auth tag.
		ciphertext := aead.Seal(nonce, nonce, plaintext, nil)

		metadata := map[string][]byte{
			converter.MetadataEncoding: []byte(encryptedEncoding),
		}
		// Stamp the key id so Decode can pick the right key. Omitted for the
		// legacy key to keep the wire format identical to the pre-rotation codec.
		if c.primaryID != legacyKeyID {
			metadata[metadataKeyID] = []byte(c.primaryID)
		}
		result[i] = &commonv1.Payload{Metadata: metadata, Data: ciphertext}
	}
	return result, nil
}

func (c *EncryptionCodec) Decode(payloads []*commonv1.Payload) ([]*commonv1.Payload, error) {
	result := make([]*commonv1.Payload, len(payloads))
	for i, p := range payloads {
		// Pass through anything this codec didn't encrypt (legacy history).
		if !isEncrypted(p) {
			result[i] = p
			continue
		}

		// Absent key-id resolves to the legacy key.
		keyID := string(p.GetMetadata()[metadataKeyID])
		aeads, ok := c.keys[keyID]
		if !ok {
			return nil, fmt.Errorf("encryption codec: no key for id %q", keyID)
		}

		plaintext, slot, err := open(aeads, p.GetData())
		if err != nil {
			return nil, fmt.Errorf("encryption codec: decrypt with key %q: %w", keyID, err)
		}

		var restored commonv1.Payload
		if err := restored.Unmarshal(plaintext); err != nil {
			return nil, fmt.Errorf("encryption codec: unmarshal payload: %w", err)
		}
		if c.decoded != nil {
			// previous=true: only the legacy slot's previous key opened it. Under a
			// KEY/PREVIOUS rotation this is what must reach zero before PREVIOUS
			// is removed.
			c.decoded.Add(context.Background(), 1, metric.WithAttributes(
				attribute.String("key_id", keyID), attribute.Bool("previous", slot > 0)))
		}
		result[i] = &restored
	}
	return result, nil
}

// open tries each key in turn; GCM authenticates, so a wrong key fails cleanly.
// It returns the index of the key that opened the data, or the first key's
// error when none does.
func open(aeads []cipher.AEAD, data []byte) ([]byte, int, error) {
	var firstErr error
	for i, aead := range aeads {
		ns := aead.NonceSize()
		if len(data) < ns {
			return nil, 0, fmt.Errorf("ciphertext shorter than nonce")
		}
		plaintext, err := aead.Open(nil, data[:ns], data[ns:], nil)
		if err == nil {
			return plaintext, i, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, 0, firstErr
}

func isEncrypted(p *commonv1.Payload) bool {
	return string(p.GetMetadata()[converter.MetadataEncoding]) == encryptedEncoding
}

// NeedsReseal reports whether p is not yet sealed under the primary key: it is
// unencrypted, encrypted under another key id, or (for the legacy slot, which
// holds both NUDGEBEE_ENCRYPTION_KEY and its previous key under the same empty
// id) not openable by the current key alone.
func (c *EncryptionCodec) NeedsReseal(p *commonv1.Payload) bool {
	if !isEncrypted(p) {
		return true
	}
	keyID := string(p.GetMetadata()[metadataKeyID])
	if keyID != c.primaryID {
		return true
	}
	aeads := c.keys[keyID]
	if len(aeads) < 2 {
		return false
	}
	_, _, err := open(aeads[:1], p.GetData())
	return err != nil
}

// Reseal decrypts p with whichever key sealed it and encrypts it again under
// the primary key. Only the encryption layer changes; anything inside it (a
// compressed payload, say) is carried over as is. A payload that was never
// encrypted comes back encrypted.
func (c *EncryptionCodec) Reseal(p *commonv1.Payload) (*commonv1.Payload, error) {
	decoded, err := c.Decode([]*commonv1.Payload{p})
	if err != nil {
		return nil, err
	}
	encoded, err := c.Encode(decoded)
	if err != nil {
		return nil, err
	}
	return encoded[0], nil
}
