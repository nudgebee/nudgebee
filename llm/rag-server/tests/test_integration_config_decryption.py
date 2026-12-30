"""Secrets reach a provider decrypted, or not at all.

An integration's API key is stored encrypted and the row says so. Serving the stored
form authenticates with ciphertext, and the provider answers "API key not valid" on a
key that is perfectly good — with nothing in the error pointing at the real cause.
"""

from types import SimpleNamespace

import pytest
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

from rag.core.utils import db_query

KEY_HEX = "00" * 32


def encrypt(plaintext: str) -> str:
    nonce = b"\x01" * 12
    return (nonce + AESGCM(bytes.fromhex(KEY_HEX)).encrypt(nonce, plaintext.encode(), None)).hex()


class FakeConnection:
    def __init__(self, rows):
        self.rows = rows

    def execute(self, *args, **kwargs):
        return self.rows

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


@pytest.fixture
def fetch(monkeypatch):
    monkeypatch.setattr(db_query.Config, "nudgebee_encryption_key", KEY_HEX)

    def run(rows):
        monkeypatch.setattr(db_query, "engine", type("E", (), {"connect": lambda self: FakeConnection(rows)})())
        return db_query.get_llm_integration_config("i1")

    return run


def row(name, value, is_encrypted=False):
    return SimpleNamespace(name=name, value=value, is_encrypted=is_encrypted)


def test_an_encrypted_secret_is_decrypted_before_it_is_served(fetch):
    config = fetch([row("llm_provider_api_key", encrypt("AIzaREALKEY"), is_encrypted=True)])

    assert config["llm_provider_api_key"] == "AIzaREALKEY"


def test_plain_values_are_untouched(fetch):
    config = fetch([row("llm_model_name", "gemini-3.7-flash"), row("llm_provider", "googleai")])

    assert config == {"llm_model_name": "gemini-3.7-flash", "llm_provider": "googleai"}


def test_a_secret_that_cannot_be_decrypted_is_left_unset(fetch):
    # Falling back to configuration is recoverable. Authenticating with ciphertext is a
    # provider error nobody can trace back to this line.
    config = fetch([row("llm_provider_api_key", "not-hex-at-all", is_encrypted=True), row("llm_provider", "googleai")])

    assert "llm_provider_api_key" not in config
    assert config["llm_provider"] == "googleai"


def test_an_empty_secret_stays_empty(fetch):
    config = fetch([row("llm_provider_api_key", "", is_encrypted=True)])

    assert config["llm_provider_api_key"] == ""


def test_the_stored_form_never_reaches_the_caller(fetch):
    stored = encrypt("AIzaREALKEY")
    config = fetch([row("llm_provider_api_key", stored, is_encrypted=True)])

    assert stored not in config.values()


# Golden vectors shared by every NUDGEBEE_ENCRYPTION_KEY helper's tests.
KEY_A = "11" * 32
KEY_B = "22" * 32
CT_A = "a1a1a1a1a1a1a1a1a1a1a1a16fa5f4e19c470579a69deba0456236d652def77a138a07a7984c87f615231ed0c7554f"
CT_B = "b2b2b2b2b2b2b2b2b2b2b2b2da4708344b05defb161487a18eb4015de6db6fc25f5092f6268385f283c0c8e665fcdd"


@pytest.fixture
def rotation_keys(monkeypatch):
    def set_keys(key, previous):
        monkeypatch.setattr(db_query.Config, "nudgebee_encryption_key", key)
        monkeypatch.setattr(db_query.Config, "nudgebee_encryption_key_previous", previous)

    return set_keys


def test_decrypt_tries_previous_key(rotation_keys):
    rotation_keys(KEY_B, KEY_A)
    assert db_query.decrypt_value(CT_A) == "rotation-vector-old"
    assert db_query.decrypt_value(CT_B) == "rotation-vector-new"


def test_decrypt_without_previous_fails_visibly(rotation_keys, caplog):
    rotation_keys(KEY_B, "")
    # Unchanged contract: an undecryptable value comes back as-is, but now with a signal.
    assert db_query.decrypt_value(CT_A) == CT_A
    assert "event=decrypt_failed service=rag-server store=integration_config_values" in caplog.text


def test_primary_key_ciphertext_round_trips(rotation_keys):
    nonce = b"\x02" * 12
    stored = (nonce + AESGCM(bytes.fromhex(KEY_B)).encrypt(nonce, b"rotated", None)).hex()
    rotation_keys(KEY_B, KEY_A)
    assert db_query.decrypt_value(stored) == "rotated"
    rotation_keys(KEY_A, "")
    assert db_query.decrypt_value(stored) == stored


@pytest.mark.parametrize("bad", ["zz", KEY_A[:62], KEY_A + "11", "g" + KEY_A[1:]])
def test_invalid_previous_key_fails_startup(rotation_keys, bad):
    rotation_keys(KEY_B, bad)
    with pytest.raises(ValueError):
        db_query.check_encryption_keys()


def test_startup_logs_fingerprints_not_keys(rotation_keys, caplog):
    rotation_keys(KEY_B, KEY_A)
    with caplog.at_level("INFO", logger=db_query.logger.name):
        db_query.check_encryption_keys()
    assert "encryption_key_fp=9f72ea0c" in caplog.text
    assert "encryption_key_previous_fp=02d449a3" in caplog.text
    assert KEY_A not in caplog.text and KEY_B not in caplog.text
