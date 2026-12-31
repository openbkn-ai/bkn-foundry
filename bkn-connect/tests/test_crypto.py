# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

import base64
import json

import pytest

from app.crypto import (
    KeyMissing,
    KeyRing,
    SecretKeyError,
    env_aad,
    grant_aad,
    key_id,
    new_key_entry,
)

VALUES = {"Authorization": "Bearer 令牌"}
AAD = env_aad("c1", "prod")


def test_round_trip_does_not_show_the_value():
    ring = KeyRing(new_key_entry())
    kid, blob = ring.encrypt(VALUES, AAD)
    assert kid == ring.current
    assert b"Bearer" not in base64.b64decode(blob)
    assert ring.decrypt(kid, blob, AAD) == VALUES
    assert ring.encrypt(VALUES, AAD)[1] != blob


@pytest.mark.parametrize(
    "other",
    [
        env_aad("c2", "prod"),
        env_aad("c1", "test"),
        grant_aad("c1", "prod", "shared"),
        grant_aad("c1", "prod", "user:u1"),
    ],
)
def test_a_ciphertext_copied_to_another_row_does_not_decrypt(other):
    ring = KeyRing(new_key_entry())
    kid, blob = ring.encrypt(VALUES, AAD)
    with pytest.raises(SecretKeyError):
        ring.decrypt(kid, blob, other)


def test_rotation_the_first_key_encrypts_and_every_key_decrypts():
    old, new = new_key_entry(), new_key_entry()
    kid, blob = KeyRing(old).encrypt(VALUES, AAD)
    both = KeyRing(f"{new}, {old}\n")
    assert both.current == new.split(":")[0]
    assert both.decrypt(kid, blob, AAD) == VALUES
    with pytest.raises(KeyMissing) as missing:
        KeyRing(new).decrypt(kid, blob, AAD)
    assert missing.value.key_id == kid
    assert kid in both and kid not in KeyRing(new)


def test_a_replaced_key_cannot_keep_the_old_id():
    old, new = new_key_entry(), new_key_entry()
    with pytest.raises(SecretKeyError, match="does not match its id"):
        KeyRing(f"{old.split(':')[0]}:{new.split(':')[1]}")


@pytest.mark.parametrize(
    "spec", ["", " , ", "k1", "k1:not base64!", "k1:" + base64.b64encode(b"x" * 16).decode()]
)
def test_unusable_keys_are_refused(spec):
    with pytest.raises(SecretKeyError):
        KeyRing(spec)


def test_errors_do_not_quote_the_key():
    secret = base64.b64encode(b"k" * 32).decode()
    for spec in (secret, f"wrong:{secret}", f"{secret}!"):
        with pytest.raises(SecretKeyError) as error:
            KeyRing(spec)
        assert secret[:12] not in str(error.value)


def test_key_id_is_fixed():
    # The installer and mini compute it too: a change here would orphan every stored credential.
    assert key_id(b"\0" * 32) == "66687aad"
    assert json.dumps(new_key_entry()).count(":") == 1
