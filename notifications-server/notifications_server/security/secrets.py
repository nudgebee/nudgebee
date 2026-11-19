"""AES-256-GCM encrypt/decrypt for integration secrets, byte-compatible with
api-server's common.Encrypt / common.Decrypt (services/common/secrets.go).

Storage format: hex(nonce[12] || ciphertext || tag[16]); the key is the shared
NUDGEBEE_ENCRYPTION_KEY (64 hex chars = 32 bytes). This lets notifications-server
read and write the same encrypted integration_config_values rows as api-server,
so Slack/MS Teams OAuth tokens live encrypted at rest.

Key rotation: decrypt() also tries NUDGEBEE_ENCRYPTION_KEY_PREVIOUS when it is set;
encrypt() only ever uses NUDGEBEE_ENCRYPTION_KEY. The format carries no key id, and
GCM authenticates, so a wrong key fails cleanly and trying each one is safe.
"""

import hashlib
import logging
import os

from cryptography.exceptions import InvalidTag
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

from notifications_server.configs.settings import settings

_NONCE_BYTES = 12
_MIN_LEN = _NONCE_BYTES + 16  # 12-byte nonce + 16-byte GCM tag (empty plaintext)


def _key() -> bytes:
    raw = settings.nudgebee_encryption_key
    if not raw:
        raise ValueError("NUDGEBEE_ENCRYPTION_KEY is not configured")
    return bytes.fromhex(raw)


def _encrypt(plaintext: str, key: bytes) -> str:
    nonce = os.urandom(_NONCE_BYTES)
    ciphertext = AESGCM(key).encrypt(nonce, plaintext.encode(), None)
    return (nonce + ciphertext).hex()


def _decrypt(encrypted: str, key: bytes) -> str:
    data = bytes.fromhex(encrypted)
    if len(data) < _MIN_LEN:
        raise ValueError("invalid encrypted value: too short")
    nonce, ciphertext = data[:_NONCE_BYTES], data[_NONCE_BYTES:]
    return AESGCM(key).decrypt(nonce, ciphertext, None).decode()


def encrypt(plaintext: str) -> str:
    """Encrypt a secret to api-server's storage format. Empty input returns empty
    (matches api-server, which stores empty values without encryption)."""
    if not plaintext:
        return ""
    return _encrypt(plaintext, _key())


def decrypt(encrypted: str) -> str:
    """Decrypt a value produced by encrypt() or api-server common.Encrypt, trying
    the previous key when the primary one fails. Empty input returns empty so
    callers can pass through unset secrets safely."""
    if not encrypted:
        return ""
    try:
        return _decrypt(encrypted, _key())
    except InvalidTag:
        previous = settings.nudgebee_encryption_key_previous
        if not previous:
            raise
        return _decrypt(encrypted, bytes.fromhex(previous))


def _fingerprint(hex_key: str) -> str:
    """First 8 hex chars of sha256 over the decoded key bytes; never the key."""
    if not hex_key:
        return "unset"
    try:
        return hashlib.sha256(bytes.fromhex(hex_key)).hexdigest()[:8]
    except ValueError:
        return f"invalid(len={len(hex_key)})"


def log_key_fingerprints() -> None:
    """Log which keys this process holds, as fingerprints, once at startup."""
    fields = {"encryption_key_fp": _fingerprint(settings.nudgebee_encryption_key)}
    if settings.nudgebee_encryption_key_previous:
        fields["encryption_key_previous_fp"] = _fingerprint(settings.nudgebee_encryption_key_previous)
    logging.getLogger(__name__).info(
        "encryption keys loaded %s", " ".join(f"{k}={v}" for k, v in fields.items()), extra=fields
    )
