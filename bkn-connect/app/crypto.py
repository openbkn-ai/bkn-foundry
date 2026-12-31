# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Encryption of credentials at rest.

The keys are one line, ``<id>:<base64 of 32 bytes>,<id>:<base64 of 32 bytes>``. The first key
encrypts, every listed key decrypts. A key's id is the start of its SHA-256, checked when the keys
are read: a key that was replaced cannot go by the old one's id, so an id that is not listed always
means "this credential's key is missing" and never "the data is damaged".

A ciphertext is bound to the row it belongs to (``env_aad``, ``grant_aad``): copied to another
connection, environment or holder it does not decrypt.

``python -m app.crypto`` prints a new entry.
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
from typing import Any

from cryptography.exceptions import InvalidTag
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

KEY_BYTES = 32
NONCE_BYTES = 12


class SecretKeyError(ValueError):
    """The configured keys cannot be used, or a ciphertext does not belong where it was read."""


class KeyMissing(SecretKeyError):
    """The key a credential was encrypted with is not configured. Putting it back is enough."""

    def __init__(self, key_id: str):
        super().__init__(f"encryption key {key_id} is not configured")
        self.key_id = key_id


def key_id(key: bytes) -> str:
    return hashlib.sha256(key).hexdigest()[:8]


def new_key_entry() -> str:
    key = os.urandom(KEY_BYTES)
    return f"{key_id(key)}:{base64.b64encode(key).decode('ascii')}"


def env_aad(connection_id: str, env: str) -> str:
    return f"connection:{connection_id}:{env}"


def grant_aad(connection_id: str, env: str, holder: str) -> str:
    return f"grant:{connection_id}:{env}:{holder}"


class KeyRing:
    def __init__(self, spec: str):
        self._keys: dict[str, bytes] = {}
        # Errors name the position, not the text: a malformed entry may be a key without its id.
        for position, entry in enumerate((e.strip() for e in spec.split(",")), 1):
            if not entry:
                continue
            kid, _, encoded = entry.partition(":")
            try:
                key = base64.b64decode(encoded, validate=True)
            except ValueError:
                raise SecretKeyError(f"encryption key {position} is not base64") from None
            if len(key) != KEY_BYTES:
                raise SecretKeyError(f"encryption key {position} is not <id>:<base64 of {KEY_BYTES} bytes>")
            if kid != key_id(key):
                raise SecretKeyError(
                    f"encryption key {position} does not match its id: the id is the first 8 hex digits "
                    "of the key's SHA-256"
                )
            self._keys[kid] = key
        if not self._keys:
            raise SecretKeyError("no encryption key is configured")
        self.current = next(iter(self._keys))

    def __contains__(self, kid: object) -> bool:
        return kid in self._keys

    def encrypt(self, values: dict[str, Any], aad: str) -> tuple[str, str]:
        """The id of the key used, and the ciphertext."""
        nonce = os.urandom(NONCE_BYTES)
        data = json.dumps(values, ensure_ascii=False).encode("utf-8")
        blob = nonce + AESGCM(self._keys[self.current]).encrypt(nonce, data, aad.encode("utf-8"))
        return self.current, base64.b64encode(blob).decode("ascii")

    def decrypt(self, kid: str, blob: str, aad: str) -> dict[str, Any]:
        key = self._keys.get(kid)
        if key is None:
            raise KeyMissing(kid)
        raw = base64.b64decode(blob)
        try:
            data = AESGCM(key).decrypt(raw[:NONCE_BYTES], raw[NONCE_BYTES:], aad.encode("utf-8"))
        except InvalidTag:
            raise SecretKeyError("a stored credential is damaged or belongs to another row") from None
        return json.loads(data)


if __name__ == "__main__":
    print(new_key_entry())
