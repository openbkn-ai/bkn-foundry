"""Reading a what-if's data and running its script.

The data is read with Cypher through agent-retrieval's internal route, as the
account that started the run; the script runs in Execution Factory's sandbox
with the caller's token and no credential handed to it. Failures are worded for
the person, or for the AI to fix the model by, and say which they are.
"""

from __future__ import annotations

import asyncio
import json
import re
import time
from dataclasses import dataclass
from typing import Any

import aiohttp

from app.auth import caller_token
from app.config import config
from app.core.whatif import chain, spec
from app.commons.i18n import whatif as wi

CONCURRENCY = 3
TIMEOUT_S = 60
_DECIMAL_TEXT = re.compile(r"^-?\d+\.\d+$")
_NUMBER_TYPES = re.compile(r"^(decimal|float|double|number|numeric|integer|int|long|short|byte)", re.IGNORECASE)

# Runs in the sandbox as the handler: the script, the rows and the values arrive in the event.
# What the script asks of a row that its query does not return comes back as "absent", by query:
# it reads as empty, and so whatever the script decides by it comes to nothing.
RUNNER = '''
import json
import linecache
import os
import traceback


class _Row(dict):
    __slots__ = ("_name", "_columns", "_absent")

    def _note(self, key):
        if key not in self and key not in self._columns:
            self._absent.setdefault(self._name, set()).add(str(key))

    def get(self, key, default=None):
        self._note(key)
        return dict.get(self, key, default)

    def __getitem__(self, key):
        self._note(key)
        return dict.__getitem__(self, key)


def _rows(data, absent):
    for name, rows in list(data.items()):
        if not isinstance(rows, list):
            continue
        # A query's columns are those of any of its rows: a row may leave out an empty one.
        columns = set()
        for row in rows:
            if isinstance(row, dict):
                columns.update(row)
        kept = []
        for row in rows:
            if isinstance(row, dict):
                row = _Row(row)
                row._name, row._columns, row._absent = name, columns, absent
            kept.append(row)
        data[name] = kept
    return data


def handler(event):
    # The rows were read outside; the script must read nothing as the user.
    if os.environ.get("BKN_TOKEN"):
        return {"refused": "credential"}
    code = event.get("code") or ""
    linecache.cache["<model>"] = (len(code), None, code.splitlines(True), "<model>")
    absent = {}
    data = _rows(event.get("data") or {}, absent)
    scope = {"__name__": "__model__", "data": data, "params": event.get("params") or {}}
    try:
        exec(compile(code, "<model>", "exec"), scope)
    except BaseException as exc:
        frames = [f for f in traceback.extract_tb(exc.__traceback__) if f.filename == "<model>"]
        lines = traceback.format_list(frames) + traceback.format_exception_only(type(exc), exc)
        return {"error": "".join(lines)[-4000:]}
    result = scope.get("result")
    try:
        result = json.loads(json.dumps(result, default=str, ensure_ascii=False, allow_nan=False))
    except (TypeError, ValueError) as exc:
        return {"error": "result cannot be kept (NaN or infinity are not allowed): %s" % exc}
    return {"result": result, "absent": {name: sorted(keys) for name, keys in absent.items()}}
'''


class SandboxError(Exception):
    """A failure worded for the person, or for the AI to fix the model by.

    kind: query (a query the AI wrote), script (its script), result (what the
    script set), access (the account may not do it) or sandbox (the platform):
    the last two are not the model's to fix.
    """

    def __init__(self, message: str, kind: str, reason: str | None = None):
        super().__init__(message)
        self.kind = kind
        # The error itself, without the output the script printed before it (in the message).
        self.reason = reason


@dataclass(frozen=True)
class Caller:
    """Who a run reads and runs as: the account that started it, and its token
    for the sandbox."""

    account_id: str
    account_type: str
    token: str | None


def current_caller(account_id: str, account_type: str) -> Caller:
    return Caller(account_id, account_type, caller_token())


def _key_value(entry: Any) -> Any:
    if not isinstance(entry, dict):
        return entry
    value, kind = entry.get("value"), entry.get("type")
    if isinstance(value, str) and isinstance(kind, str) and _NUMBER_TYPES.match(kind):
        number = _finite(value)
        return number if number is not None else value
    return value


def _finite(text: str) -> float | int | None:
    try:
        number = float(text)
    except ValueError:
        return None
    if number != number or number in (float("inf"), float("-inf")):
        return None
    return int(number) if number.is_integer() and re.fullmatch(r"-?\d+", text.strip()) else number


def plain_value(value: Any, column_type: str | None = None) -> Any:
    """A Cypher value as plain JSON: numbers sent as text become numbers, an instance its type and key."""
    if isinstance(value, list):
        return [plain_value(item) for item in value]
    if isinstance(value, dict):
        if value.get("kind") == "object" and isinstance(value.get("key"), dict):
            key = {name: _key_value(entry) for name, entry in value["key"].items()}
            return {"type": value.get("object_type_id"), **key}
        return {k: plain_value(v) for k, v in value.items()}
    if isinstance(value, str):
        numeric = (column_type is not None and bool(_NUMBER_TYPES.match(column_type))) or bool(_DECIMAL_TEXT.match(value))
        if numeric and value.strip():
            number = _finite(value)
            if number is not None:
                return number
    return value


def _error_parts(body: Any) -> list[tuple[str, int, str]]:
    """What a failed request says, outermost first: (key, depth, text)."""
    parts: list[tuple[str, int, str]] = []

    def collect(value: Any, key: str, depth: int) -> None:
        if isinstance(value, str):
            if value and all(value != text for _, _, text in parts):
                parts.append((key, depth, value))
        elif isinstance(value, dict) and depth < 4:
            for name in ("description", "details", "message", "error_details"):
                collect(value.get(name), name, depth + 1)

    collect(body, "", 0)
    return parts


def _error_text(status: int, body: Any) -> str:
    """A failed request as the service words it: its description first and the reason after."""
    parts = [text for _, _, text in _error_parts(body)]
    return wi.text("compute.error_text.1").join(parts)[:600] if parts else f"HTTP {status}"


def _error_reason(status: int, body: Any) -> str:
    """Why a request failed, for people: the innermost description's first sentence, past the
    general one wrapped around it ("the request is invalid"); else the last thing it says."""
    parts = _error_parts(body)
    described = [text for key, _, text in parts if key == "description"]
    reason = described[-1] if described else (parts[-1][2] if parts else f"HTTP {status}")
    return reason.split(wi.SENTENCE_END)[0][:200]


async def _read_body(response: aiohttp.ClientResponse) -> Any:
    text = await response.text()
    try:
        return json.loads(text) if text else None
    except ValueError:
        return text[:600]


async def cypher(caller: Caller, kn_id: str, query: str, parameters: dict | None = None) -> tuple[list[dict], bool]:
    """One query's rows, and whether the route cut them. `parameters` are the query's $names
    (a query that names none of them reads as without them)."""
    async with aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=120)) as client:
        async with client.post(
            f"{config.AGENT_RETRIEVAL_PRIVATE_BASE}/kn/run_cypher",
            params={"response_format": "json"},
            json={"kn_id": kn_id, "query": query, **({"parameters": parameters} if parameters is not None else {})},
            headers={"x-account-id": caller.account_id, "x-account-type": caller.account_type},
        ) as response:
            body = await _read_body(response)
            if response.status != 200:
                raise _QueryFailed(_error_text(response.status, body), _error_reason(response.status, body))
    body = body if isinstance(body, dict) else {}
    types = {c.get("name"): c.get("type") for c in body.get("columns") or [] if isinstance(c, dict)}
    rows = [
        {k: plain_value(v, types.get(k)) for k, v in entry.items()}
        for entry in body.get("entries") or []
        if isinstance(entry, dict)
    ]
    return rows, bool(body.get("limited"))


class _QueryFailed(Exception):
    """A query the platform turned down: all it said, for the AI to fix the query by, and why in
    short, for people."""

    def __init__(self, text: str, reason: str):
        super().__init__(text)
        self.reason = reason


async def read_data(caller: Caller, kn_id: str, queries: dict[str, str], parameters: dict | None = None) -> dict:
    """Reads every query, a few at once, each with the same `parameters`; one that names the
    values another read (chain) once that one has, with them. Refuses one that may have been
    cut. Returns {"rows": {name: count}, "data": {name: rows}, "read_at": when the reading
    started, in milliseconds}."""
    problems = spec.query_problems(queries) or chain.problems(queries)
    if problems:
        raise SandboxError("\n".join(problems), "query")
    gate = asyncio.Semaphore(CONCURRENCY)
    read_at = int(time.time() * 1000)
    data: dict[str, list[dict]] = {}

    async def run(text: str, given: dict | None) -> tuple[list[dict], bool]:
        return await cypher(caller, kn_id, text, given)

    async def read_one(name: str, query: str) -> tuple[str, list[dict]]:
        async with gate:
            try:
                rows, full = await chain.read_query(run, name, query, parameters, data)
            except chain.Unbound as error:
                raise SandboxError(str(error), "query") from None
            except (_QueryFailed, aiohttp.ClientError, TimeoutError) as error:
                raise SandboxError(wi.text("compute.read_data.1", name=name, error=error), "query") from None
        if full:
            raise SandboxError(
                wi.text("compute.read_data.2", name=name, len=len(rows)),
                "query",
            )
        return name, rows

    for wave in chain.waves(queries):
        data.update(await asyncio.gather(*(read_one(name, queries[name]) for name in wave)))
    read = [(name, data[name]) for name in queries]
    total = sum(len(rows) for _, rows in read)
    if total > spec.TOTAL_ROWS_MAX:
        raise SandboxError(wi.text("compute.read_data.3", total=total, TOTAL_ROWS_MAX=spec.TOTAL_ROWS_MAX), "query")
    return {"rows": {name: len(rows) for name, rows in read}, "data": dict(read), "read_at": read_at}


async def run_script(caller: Caller, code: str, data: dict, values: dict) -> dict:
    """Runs the script on the rows and the values in the sandbox, with no
    credential. Returns {"output": printed text, "result": the checked result,
    "absent": the columns it read that its queries do not return, by query}."""
    if not config.WHATIF_SANDBOX_URL:
        raise SandboxError(wi.text("compute.run_script.1"), "sandbox")
    if not caller.token:
        raise SandboxError(wi.text("compute.run_script.2"), "access")
    payload = {
        "code": RUNNER,
        "language": "python",
        "event": {"code": code, "data": data, "params": values},
        "timeout": TIMEOUT_S,
        "source": "workshop_sandbox",
        "forward_credential": False,
    }
    try:
        async with aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=TIMEOUT_S + 30)) as client:
            async with client.post(
                config.WHATIF_SANDBOX_URL, json=payload, headers={"Authorization": caller.token}
            ) as response:
                body = await _read_body(response)
                status = response.status
    except (aiohttp.ClientError, TimeoutError) as error:
        raise SandboxError(wi.text("compute.run_script.3", error=error), "sandbox") from None
    if status == 401:
        raise SandboxError(wi.text("compute.run_script.4"), "access")
    if status == 403:
        raise SandboxError(wi.text("compute.run_script.5"), "access")
    if status == 504:
        raise SandboxError(wi.text("compute.run_script.6", TIMEOUT_S=TIMEOUT_S), "script")
    if status != 200:
        raise SandboxError(wi.text("compute.run_script.7", _error_text=_error_text(status, body)), "sandbox")
    answer = body if isinstance(body, dict) else {}
    output = answer.get("stdout") if isinstance(answer.get("stdout"), str) else ""
    outcome = answer.get("result") if isinstance(answer.get("result"), dict) else None
    if outcome is None or answer.get("exit_code"):
        reason = (
            (answer.get("stderr") if isinstance(answer.get("stderr"), str) and answer.get("stderr") else None)
            or (answer.get("error_message") if isinstance(answer.get("error_message"), str) and answer.get("error_message") else None)
            or wi.text("compute.run_script.8")
        )
        raise SandboxError(wi.text("compute.run_script.9", item=reason[-4000:]), "script")
    if outcome.get("refused"):
        raise SandboxError(wi.text("compute.run_script.10"), "sandbox")
    if isinstance(outcome.get("error"), str):
        before = wi.text("compute.run_script.11", item=output[:1500]) if output.strip() else ""
        raise SandboxError(wi.text("compute.run_script.12", error=outcome['error'], before=before), "script", outcome["error"])
    result = spec.result_of(outcome.get("result"))
    if isinstance(result, str):
        raise SandboxError(result, "result")
    absent = outcome.get("absent") if isinstance(outcome.get("absent"), dict) else {}
    return {
        "output": output,
        "result": result,
        "absent": {
            name: [key for key in keys if isinstance(key, str)]
            for name, keys in absent.items()
            if isinstance(name, str) and isinstance(keys, list) and keys
        },
    }
