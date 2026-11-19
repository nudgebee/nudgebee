"""Locks notifications-server AES-256-GCM to api-server's on-disk format so the two
services can read each other's encrypted integration_config_values.

The vector is a deterministic (fixed all-zero 12-byte nonce) output of api-server's
common.Encrypt format — hex(nonce || ciphertext || tag) — for the key and plaintext
below. Regenerate with an equivalent Go AES-256-GCM seal if the format ever changes.
"""

import logging

import pytest
from cryptography.exceptions import InvalidTag
from pydantic import ValidationError

from notifications_server.configs.settings import Settings
from notifications_server.security import secrets

_KEY_HEX = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
_GO_VECTOR = "00000000000000000000000060c9d1b9d04ee6d825c1c7417d5efee9ff3533305cee123478c80f98ffe0457bcdb2b7b8395a01"
_PLAINTEXT = "nudgebee-interop-vector"


def test_decrypts_go_produced_vector():
    key = bytes.fromhex(_KEY_HEX)
    assert secrets._decrypt(_GO_VECTOR, key) == _PLAINTEXT


def test_round_trip():
    key = bytes.fromhex(_KEY_HEX)
    blob = secrets._encrypt("xoxb-some-secret-token", key)
    assert blob != "xoxb-some-secret-token"
    assert secrets._decrypt(blob, key) == "xoxb-some-secret-token"


def test_public_api_via_settings(monkeypatch):
    monkeypatch.setattr(secrets.settings, "nudgebee_encryption_key", _KEY_HEX)
    blob = secrets.encrypt("hello")
    assert secrets.decrypt(blob) == "hello"
    assert secrets.encrypt("") == ""
    assert secrets.decrypt("") == ""


# Golden vectors shared by every NUDGEBEE_ENCRYPTION_KEY helper's tests.
_KEY_A = "11" * 32
_KEY_B = "22" * 32
_CT_A = "a1a1a1a1a1a1a1a1a1a1a1a16fa5f4e19c470579a69deba0456236d652def77a138a07a7984c87f615231ed0c7554f"
_CT_B = "b2b2b2b2b2b2b2b2b2b2b2b2da4708344b05defb161487a18eb4015de6db6fc25f5092f6268385f283c0c8e665fcdd"


def _rotation_keys(monkeypatch, key, previous):
    monkeypatch.setattr(secrets.settings, "nudgebee_encryption_key", key)
    monkeypatch.setattr(secrets.settings, "nudgebee_encryption_key_previous", previous)


def test_decrypt_tries_previous_key(monkeypatch):
    _rotation_keys(monkeypatch, _KEY_B, _KEY_A)
    assert secrets.decrypt(_CT_A) == "rotation-vector-old"
    assert secrets.decrypt(_CT_B) == "rotation-vector-new"


def test_decrypt_without_previous_rejects_old_ciphertext(monkeypatch):
    _rotation_keys(monkeypatch, _KEY_B, "")
    with pytest.raises(InvalidTag):
        secrets.decrypt(_CT_A)


def test_encrypt_uses_only_primary_key(monkeypatch):
    _rotation_keys(monkeypatch, _KEY_B, _KEY_A)
    blob = secrets.encrypt("rotated")
    assert secrets.decrypt(blob) == "rotated"
    _rotation_keys(monkeypatch, _KEY_A, "")
    with pytest.raises(InvalidTag):
        secrets.decrypt(blob)


@pytest.mark.parametrize("bad", ["zz", _KEY_A[:62], _KEY_A + "11", "g" + _KEY_A[1:]])
def test_invalid_previous_key_fails_settings(bad):
    with pytest.raises(ValidationError):
        Settings(nudgebee_encryption_key=_KEY_B, nudgebee_encryption_key_previous=bad)
    assert Settings(nudgebee_encryption_key=_KEY_B, nudgebee_encryption_key_previous=_KEY_A)


def test_startup_logs_fingerprints_not_keys(monkeypatch, caplog):
    _rotation_keys(monkeypatch, _KEY_B, _KEY_A)
    with caplog.at_level(logging.INFO):
        secrets.log_key_fingerprints()
    assert "encryption_key_fp=9f72ea0c" in caplog.text
    assert "encryption_key_previous_fp=02d449a3" in caplog.text
    assert _KEY_A not in caplog.text and _KEY_B not in caplog.text
