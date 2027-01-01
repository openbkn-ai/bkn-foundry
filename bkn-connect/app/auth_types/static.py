# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Fixed credentials: headers and query parameters with the same value for every caller.

``f_static_items`` lists where each one goes and its name, ``f_secret`` holds the values. Either all
items have a value or, after an import, none has: then ``f_secret`` is NULL.
"""

from __future__ import annotations

import json
import re
from collections.abc import Sequence
from typing import Any

from sqlalchemy import select, update
from sqlalchemy.engine import Engine, Row

from .. import db, state
from ..crypto import KeyMissing, KeyRing, env_aad
from ..errors import KEY_MISSING, RequestError, invalid_parameter, reference_not_found
from ..oauth.grants import SHARED
from ..resource_types import ResourceType
from ..state import State
from .base import FORBIDDEN, Call, Item, Material, Problem, of_settings, unusable

_TOKEN = re.compile(r"[!#$%&'*+\-.^_`|~0-9A-Za-z]+")
_CONTROL = re.compile(r"[\x00-\x1f\x7f]")


class Static:
    def new(
        self, items: Sequence[Item], resource_type: ResourceType, keys: KeyRing, aad: str
    ) -> dict[str, Any]:
        _check(items, resource_type)
        given = [item.value is not None for item in items]
        if not any(given):
            return {"f_static_items": _places(items), "f_generation": 0}
        if not all(given):
            raise invalid_parameter(f"static_items.{given.index(False)}.value", "missing")
        return _sealed({item: item.value for item in items}, keys, aad, generation=1)

    def replaced(
        self, row: Row, items: Sequence[Item], resource_type: ResourceType, keys: KeyRing
    ) -> dict[str, Any]:
        """An item without a value keeps the stored one. An item that is not listed is removed."""
        _check(items, resource_type)
        stored = {_key(item) for item in _stored(row)}
        kept = [i for i, item in enumerate(items) if item.value is None]
        if len(kept) == len(items) and {_key(item) for item in items} == stored:
            return {}
        for i in kept:
            if row.f_secret is None or _key(items[i]) not in stored:
                raise invalid_parameter(f"static_items.{i}.value", "missing")
        old = _opened(row, keys) if kept else {}
        values = {item: old[_key(item)] if item.value is None else item.value for item in items}
        aad = env_aad(row.f_connection_id, row.f_env)
        return {
            **_sealed(values, keys, aad, generation=row.f_generation + 1),
            # What is known about the old credential does not hold for the new one.
            "f_rejected_at": None,
            "f_tested_at": None,
            "f_test_error": None,
        }

    def holder(self, user: str) -> str | None:
        return None

    def state(self, row: Row, keys: KeyRing) -> State:
        if row.f_secret is None:
            return state.incomplete(state.CREDENTIAL_MISSING)
        if row.f_key_id not in keys:
            return state.invalid(state.KEY_MISSING)
        return state.invalid(state.CREDENTIAL_REJECTED) if row.f_rejected_at else state.READY

    def shown(self, row: Row) -> dict[str, Any]:
        return {"static_items": json.loads(row.f_static_items)}

    def material(self, call: Call) -> Material:
        """Also after a rejection: some servers answer 401 to single tools only."""
        return self._material(call.row, call.settings.secret_keys)

    def _material(self, row: Row, keys: KeyRing) -> Material:
        if row.f_secret is None:
            raise unusable(state.CREDENTIAL_MISSING)
        if row.f_key_id not in keys:
            raise unusable(state.KEY_MISSING)
        values = _opened(row, keys)
        material = Material(row.f_generation)
        for item in _stored(row):
            (material.headers if item.place == "header" else material.query)[item.name] = values[_key(item)]
        return material

    def renewed(self, call: Call, generation: int, status: int, challenge: str) -> Material:
        row = call.row
        if row.f_generation == generation:
            if status == 403:
                # The credential was accepted; it is not allowed to do this one thing.
                raise unusable(FORBIDDEN)
            if _update(call.engine, row, generation, f_rejected_at=db.utcnow()):
                call.tell(SHARED)
                raise unusable(state.CREDENTIAL_REJECTED)
            # It was replaced in the meantime, or deleted.
            env = db.connection_env
            this = (env.c.f_connection_id == row.f_connection_id, env.c.f_env == row.f_env)
            with call.engine.connect() as c:
                row = c.execute(select(env).where(*this)).one_or_none()
            if row is None:
                raise reference_not_found()
        return self._material(row, call.settings.secret_keys)

    def tested(self, engine: Engine, row: Row, generation: int, error: str | None) -> bool:
        now = db.utcnow()
        columns = {"f_tested_at": now, "f_test_error": error}
        if error is None:
            columns["f_rejected_at"] = None
        elif error == state.CREDENTIAL_REJECTED:
            columns["f_rejected_at"] = now
        return _update(engine, row, generation, **columns)

    def problems(self, engine: Engine, row: Row, holder: str) -> list[Problem]:
        return [of_settings("credential.rejected", row)] if row.f_rejected_at else []


def _update(engine: Engine, row: Row, generation: int, **columns: Any) -> bool:
    """Only if ``generation`` is still the current one."""
    env = db.connection_env
    this = (env.c.f_connection_id == row.f_connection_id, env.c.f_env == row.f_env)
    with engine.begin() as c:
        hit = c.execute(update(env).where(*this, env.c.f_generation == generation).values(columns))
    return bool(hit.rowcount)


def _key(item: Item) -> str:
    # Header names ignore case, query parameters do not.
    return f"{item.place}:{item.name.lower() if item.place == 'header' else item.name}"


def _check(items: Sequence[Item], resource_type: ResourceType) -> None:
    if not items:
        raise invalid_parameter("static_items", "missing")
    seen = set()
    for i, item in enumerate(items):
        if item.place == "header" and not _TOKEN.fullmatch(item.name):
            reason = "not_a_header_name"
        elif item.place == "header" and resource_type.reserves(item.name):
            reason = "reserved_name"
        elif _CONTROL.search(item.name):
            reason = "control_character"
        elif _key(item) in seen:
            reason = "repeated_name"
        else:
            reason = None
        if reason:
            raise invalid_parameter(f"static_items.{i}.name", reason)
        seen.add(_key(item))
        if item.value is not None and _CONTROL.search(item.value):
            raise invalid_parameter(f"static_items.{i}.value", "control_character")


def _places(items: Sequence[Item]) -> str:
    return json.dumps([{"in": item.place, "name": item.name} for item in items], ensure_ascii=False)


def _stored(row: Row) -> list[Item]:
    return [Item(entry["in"], entry["name"]) for entry in json.loads(row.f_static_items)]


def _sealed(values: dict[Item, str], keys: KeyRing, aad: str, generation: int) -> dict[str, Any]:
    kid, secret = keys.encrypt({_key(item): value for item, value in values.items()}, aad)
    return {
        "f_static_items": _places(list(values)),
        "f_secret": secret,
        "f_key_id": kid,
        "f_generation": generation,
    }


def _opened(row: Row, keys: KeyRing) -> dict[str, str]:
    try:
        return keys.decrypt(row.f_key_id, row.f_secret, env_aad(row.f_connection_id, row.f_env))
    except KeyMissing as exc:
        raise RequestError(
            409, KEY_MISSING, f"The stored values need encryption key {exc.key_id}, which is not configured."
        ) from None
