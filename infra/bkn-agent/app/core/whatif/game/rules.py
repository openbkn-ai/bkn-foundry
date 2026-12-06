"""What a game is held to, with no AI: the checks on the roles and on each round
the AI hands in (sent back to it when they fail), how a card's settings stack
along its path, which objects a card changes, each party's own figure, and how
the cards hang together as a tree.

Records are the page's own JSON (camelCase keys), kept as plain dicts so the
page stores and renders them unchanged. Messages are worded as the page did.
Values are told the way JavaScript tells them (`1` not `1.0`), because the AI
and the page both read them that way.
"""

from __future__ import annotations

import copy
import json
import math
import re
from dataclasses import dataclass
from typing import Any, NamedTuple
from app.commons.i18n import whatif as wi
from app.commons.i18n.whatif import _MONEY

# Rounds played when the question does not say how to divide the time; at most ROUNDS_MAX when the
# AI sets them out by the question (each named by what it covers, such as the group stage).
ROUNDS = 3
ROUNDS_MAX = 6
THEME_CHARS = 20
PARTIES_MAX = 4
CARDS_MIN = 2
CARDS_MAX = 4
CHANGED_MAX = 6
# Limits the AI may hand in from the user's question.
LIMITS_MAX = 4
NEED_TYPES = ("number", "boolean", "choice", "per_object")

_ID = re.compile(r"[A-Za-z0-9_][A-Za-z0-9_-]{0,31}")
# A suggested setting's name, as the model names its own.
_NAME = re.compile(r"[a-z][a-z0-9_]{1,39}")
_DATE = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}")


class _Missing:
    """A key the AI left out, as JavaScript's undefined, apart from a null it wrote."""

    def __bool__(self) -> bool:
        return False

    def __repr__(self) -> str:
        return "MISSING"


MISSING = _Missing()


def _get(value: Any, key: str) -> Any:
    return value.get(key, MISSING) if isinstance(value, dict) else MISSING


def _nn(value: Any, default: Any) -> Any:
    """`value ?? default`."""
    return default if value is MISSING or value is None else value


def _is_num(value: Any) -> bool:
    return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)


def js_num(value: float | int) -> str:
    """A number as JavaScript's String() writes it."""
    if isinstance(value, float) and value.is_integer() and abs(value) < 1e21:
        return str(int(value))
    return str(value)


def norm(value: Any) -> Any:
    """JSON-ready, with whole floats as integers, as JSON.stringify writes them."""
    if isinstance(value, float) and value.is_integer() and abs(value) < 1e21:
        return int(value)
    if isinstance(value, dict):
        return {k: norm(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [norm(v) for v in value]
    return value


def js_json(value: Any) -> str:
    """JSON.stringify: compact, text as written."""
    return json.dumps(norm(value), ensure_ascii=False, separators=(",", ":"))


def text_of(value: Any) -> str:
    """String(value)."""
    if value is MISSING:
        return "undefined"
    if value is None:
        return "null"
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, (int, float)):
        return js_num(value)
    if isinstance(value, str):
        return value
    if isinstance(value, list):
        return ",".join("" if v is None else text_of(v) for v in value)
    return "[object Object]"


def _key(value: Any) -> str:
    """A value to count duplicates by."""
    return json.dumps(value, sort_keys=True, default=str) if value is not MISSING else "\0undefined"


# ---- the setup ----------------------------------------------------------------

# A step's objects (and the main factors', as "factors") by code: name, value and unit.
ObjectsAt = dict[str, dict[str, dict]]


@dataclass
class GameSetup:
    """The model as a game starts from it: the model, the scenario's values and what they came to."""

    model: dict
    values: dict
    base: dict
    params: dict[str, dict]
    base_objects: ObjectsAt
    # Settings on an optional step: a way of counting, not anyone's move.
    locked: set[str]
    # The objects the game is played for: fixed for the whole game, no side's move either.
    fixed: set[str]
    # The path's steps, then "factors".
    order: list[str]
    # Every value read: what a role's object and a reason's ref may name.
    seen: set[str]


def factor_key(row: dict) -> str | None:
    """A main factor's object code: given, or the code its name starts with or holds in brackets."""
    key = row.get("key")
    if isinstance(key, str) and key:
        return key
    name = text_of(_nn(row.get("name"), ""))
    match = re.match(r"([A-Za-z0-9_-]{3,})\s", name) or re.search(wi.RULES_FACTOR_KEY_PATTERN, name)
    return match.group(1) if match else None


def objects_of(result: dict) -> ObjectsAt:
    out: ObjectsAt = {}
    for sid, step in (result.get("steps") or {}).items():
        for item in step.get("items") or []:
            key = item.get("key")
            if key is not None and text_of(key) != "":
                unit = item.get("unit") or step.get("unit")
                out.setdefault(sid, {})[text_of(key)] = {
                    "name": item.get("name") or "",
                    "value": item["value"] if _is_num(item.get("value")) else 0,
                    **({"unit": unit} if unit else {}),
                }
    factors = result.get("factors") or {}
    for row in factors.get("rows") or []:
        key = factor_key(row)
        if key:
            out.setdefault("factors", {})[key] = {
                "name": row.get("name"),
                "value": row.get("value"),
                **({"unit": factors["unit"]} if factors.get("unit") else {}),
            }
    return out


def see(seen: set[str], value: Any, depth: int = 0) -> None:
    """Adds every value in `value` to what has been read."""
    if depth > 6 or value is None:
        return
    if isinstance(value, list):
        for item in value:
            see(seen, item, depth + 1)
    elif isinstance(value, dict):
        for item in value.values():
            see(seen, item, depth + 1)
    elif isinstance(value, (str, int, float)) and not isinstance(value, bool):
        text = text_of(value).strip()
        if text:
            seen.add(text)


def setup_of(model: dict, values: dict, base: dict, data: dict) -> GameSetup:
    path = model.get("path") or {}
    optional = {step["id"] for step in path.get("steps") or [] if step.get("optional")}
    seen: set[str] = set()
    see(seen, data)
    see(seen, base)
    return GameSetup(
        model=model,
        values=values,
        base=base,
        params={p["name"]: p for p in model["params"]},
        base_objects=objects_of(base),
        locked={p["name"] for p in model["params"] if p.get("type") != "objects" and p.get("at") and p["at"] in optional},
        fixed={p["name"] for p in model["params"] if p.get("type") == "objects"},
        order=[*(step["id"] for step in path.get("steps") or []), "factors"],
        seen=seen,
    )


# ---- checks -------------------------------------------------------------------


def _why_problems(setup: GameSetup, where: str, why: Any) -> list[str]:
    if not isinstance(why, list) or not why:
        return [wi.text("rules.why_problems.1", where=where)]
    out: list[str] = []
    for item in why:
        if not isinstance(item, dict) or not (item.get("ref") or item.get("ai")):
            out.append(wi.text("rules.why_problems.2", where=where))
        elif item.get("ref") and text_of(item["ref"]).strip() not in setup.seen:
            out.append(
                wi.text("rules.why_problems.3", where=where, text_of=text_of(item['ref']))
            )
    return out


def rounds_of(record: dict) -> int:
    """How many rounds the game plays: those set out with the roles, else ROUNDS."""
    planned = (record.get("roles") or {}).get("rounds")
    return len(planned) if isinstance(planned, list) and planned else ROUNDS


def planned_theme(record: dict, round_no: int) -> str | None:
    """What a round was set out to cover, when the rounds were set out."""
    planned = (record.get("roles") or {}).get("rounds")
    return planned[round_no - 1] if isinstance(planned, list) and 0 < round_no <= len(planned) else None


def _rounds_problems(rounds: Any) -> list[str]:
    if not isinstance(rounds, list) or not 1 <= len(rounds) <= ROUNDS_MAX:
        return [wi.text("rules.rounds_problems.1", ROUNDS_MAX=ROUNDS_MAX)]
    if not all(isinstance(theme, str) and 0 < len(theme.strip()) <= THEME_CHARS for theme in rounds):
        return [wi.text("rules.rounds_problems.2", THEME_CHARS=THEME_CHARS)]
    return []


def roles_problems(setup: GameSetup, input: dict) -> list[str]:
    """Problems in the roles the AI hands in, or an empty list."""
    roles = input.get("roles")
    if not isinstance(roles, list) or not roles:
        return [wi.text("rules.roles_problems.1")]
    problems: list[str] = []
    basis = input.get("basis")
    if not isinstance(basis, str) or not basis.strip():
        problems.append(wi.text("rules.roles_problems.2"))
    ids = [_key(_get(role, "id")) for role in roles]
    if len(set(ids)) != len(ids):
        problems.append(wi.text("rules.roles_problems.3"))
    parties = [role for role in roles if _get(role, "kind") == "party"]
    if len(parties) < 1 or len(parties) > PARTIES_MAX:
        problems.append(wi.text("rules.roles_problems.4", PARTIES_MAX=PARTIES_MAX, len=len(parties)))
    for role in roles:
        rid = text_of(_nn(_get(role, "id"), ""))
        if not _ID.fullmatch(rid):
            problems.append(wi.text("rules.roles_problems.5", rid=rid))
        if text_of(_get(role, "kind")) not in ("self", "party", "external"):
            problems.append(wi.text("rules.roles_problems.6", rid=rid))
        if not _get(role, "name"):
            problems.append(wi.text("rules.roles_problems.7", rid=rid))
        if _get(role, "kind") == "party":
            key = _get(_get(role, "object"), "key")
            if not key:
                problems.append(wi.text("rules.roles_problems.8", rid=rid))
            elif text_of(key).strip() not in setup.seen:
                problems.append(wi.text("rules.roles_problems.9", rid=rid, text_of=text_of(key)))
            covers = role.get("covers") if isinstance(role.get("covers"), list) else []
            if not covers:
                problems.append(wi.text("rules.roles_problems.10", rid=rid))
            for cover in covers:
                step, ckey = text_of(_get(cover, "step")), text_of(_get(cover, "key"))
                if ckey not in setup.base_objects.get(step, {}):
                    problems.append(
                        wi.text("rules.roles_problems.11", rid=rid, js_json=js_json(cover), step=step)
                    )
        levers = _get(role, "levers")
        for lever in levers if isinstance(levers, list) else []:
            pname = text_of(_get(lever, "param"))
            param = setup.params.get(pname)
            if not param:
                problems.append(wi.text("rules.roles_problems.12", rid=rid, pname=pname))
            elif param["name"] in setup.fixed:
                problems.append(wi.text("rules.roles_problems.fixed", rid=rid, name=param["name"]))
            elif param["name"] in setup.locked:
                problems.append(wi.text("rules.roles_problems.13", rid=rid, name=param['name']))
            elif param.get("type") == "per_object":
                allowed = setup.base_objects.get(param.get("at") or "", {})
                keys = _get(lever, "keys")
                bad = [k for k in (keys if isinstance(keys, list) else []) if text_of(k) not in allowed]
                if bad:
                    problems.append(
                        wi.text("rules.roles_problems.14", rid=rid, name=param['name'], js_json=js_json(bad), text_of=text_of(param.get('at')))
                    )
        if _get(role, "why"):
            problems.extend(_why_problems(setup, wi.text("rules.roles_problems.15", rid=rid), role["why"]))
    if "limits" in input:
        problems.extend(_limits_problems(input["limits"]))
        yes_no = isinstance(setup.base["headline"]["value"], bool)
        if yes_no and any(isinstance(limit, dict) and limit.get("of") == "figure" for limit in input["limits"] or []):
            problems.append(wi.text("rules.limits_problems.yes_no"))
    if input.get("rounds") is not None:
        problems.extend(_rounds_problems(input["rounds"]))
    return problems


def _limits_problems(limits: Any) -> list[str]:
    """Problems in the limits the AI hands in with the roles, or an empty list."""
    if not isinstance(limits, list):
        return [wi.text("rules.limits_problems.1")]
    if len(limits) > LIMITS_MAX:
        return [wi.text("rules.limits_problems.2", LIMITS_MAX=LIMITS_MAX)]
    problems: list[str] = []

    def number(value: Any) -> bool:
        return value is MISSING or _is_num(value)

    for index, limit in enumerate(limits):
        where = wi.text("rules.limits_problems.3", v=index + 1)
        if not isinstance(limit, dict):
            problems.append(wi.text("rules.limits_problems.4", where=where))
            continue
        label = limit.get("label")
        if not isinstance(label, str) or not label.strip():
            problems.append(wi.text("rules.limits_problems.5", where=where))
        if limit.get("of") not in ("figure", "fee"):
            problems.append(wi.text("rules.limits_problems.6", where=where))
        low, high = limit.get("min", MISSING), limit.get("max", MISSING)
        if not number(low) or not number(high):
            problems.append(wi.text("rules.limits_problems.7", where=where))
        elif low is MISSING and high is MISSING:
            problems.append(wi.text("rules.limits_problems.8", where=where))
        elif low is not MISSING and high is not MISSING and low > high:
            problems.append(wi.text("rules.limits_problems.9", where=where))
    return problems


def value_problem(setup: GameSetup, name: str, value: Any) -> str | None:
    """What is wrong with a value for a setting, or None."""
    param = setup.params.get(name)
    if not param:
        return wi.text("rules.value_problem.1", name=name, js_json=js_json(list(setup.params)))
    kind = param.get("type")
    if kind == "objects":
        return wi.text("rules.value_problem.fixed", name=name)
    if kind == "number":
        if not _is_num(value):
            return wi.text("rules.value_problem.2", name=name)
        low, high = param.get("min"), param.get("max")
        if (low is not None and value < low) or (high is not None and value > high):
            return wi.text("rules.value_problem.3", name=name, value='—' if low is None else js_num(low), value2='—' if high is None else js_num(high))
        return None
    if kind == "boolean":
        return None if isinstance(value, bool) else wi.text("rules.value_problem.4", name=name)
    options = param.get("options") or []
    if kind == "choice":
        return None if text_of(value) in options else wi.text("rules.value_problem.5", name=name, js_json=js_json(param.get('options')))
    if kind == "per_object":
        if not isinstance(value, dict) or not value:
            return wi.text("rules.value_problem.6", name=name)
        allowed = setup.base_objects.get(param.get("at") or "", {})
        bad = [key for key in value if key not in allowed]
        if bad:
            return wi.text("rules.value_problem.7", name=name, js_json=js_json(bad), text_of=text_of(param.get('at')), js_json2=js_json(list(allowed)))
        ways = [way for way in value.values() if text_of(way) not in options]
        return wi.text("rules.value_problem.8", name=name, js_json=js_json(ways), js_json2=js_json(param.get('options'))) if ways else None
    return None if isinstance(value, str) else wi.text("rules.value_problem.9", name=name)


class Expect(NamedTuple):
    """The round the page waits for: its number, the card it follows and the day it must start after."""

    round: int
    parent: str
    after: str


def round_problems(setup: GameSetup, record: dict, expect: Expect, input: dict) -> list[str]:
    """Problems in a round the AI hands in, or an empty list."""
    problems: list[str] = []
    got = input.get("round")
    if isinstance(got, bool) or got != expect.round:
        problems.append(wi.text("rules.round_problems.1", round=expect.round))
    if input.get("parent") != expect.parent:
        problems.append(wi.text("rules.round_problems.2", parent=expect.parent))
    start, end = text_of(_nn(input.get("from"), "")), text_of(_nn(input.get("to"), ""))
    if not _DATE.fullmatch(start) or not _DATE.fullmatch(end):
        problems.append(wi.text("rules.round_problems.3"))
    else:
        if start <= expect.after:
            problems.append(wi.text("rules.round_problems.4", after=expect.after))
        if end < start:
            problems.append(wi.text("rules.round_problems.5"))
    cards = input.get("cards")
    if not isinstance(cards, list) or len(cards) < CARDS_MIN or len(cards) > CARDS_MAX:
        return [*problems, wi.text("rules.round_problems.6", CARDS_MIN=CARDS_MIN, CARDS_MAX=CARDS_MAX)]
    roles = (record.get("roles") or {}).get("roles") or []
    role_ids = {role["id"] for role in roles}
    ids = [_key(_get(card, "id")) for card in cards]
    if len(set(ids)) != len(ids):
        problems.append(wi.text("rules.round_problems.7"))
    # The settings named so far, by earlier cards and by this round's: one name, one kind of setting.
    named = {need["name"]: need["type"] for need in needs_of(record) if need.get("type")}
    total = 0.0
    for card in cards:
        cid = text_of(_nn(_get(card, "id"), ""))
        if not _ID.fullmatch(cid):
            problems.append(wi.text("rules.round_problems.8", cid=cid))
        if cid in record["cards"]:
            problems.append(wi.text("rules.round_problems.9", cid=cid))
        p = _get(card, "p")
        if not _is_num(p) or not (0 < p <= 1):
            problems.append(wi.text("rules.round_problems.10", cid=cid))
        else:
            total += p
        title = _get(card, "title")
        if not title:
            problems.append(wi.text("rules.round_problems.11", cid=cid))
        elif _MONEY.search(text_of(title)):
            problems.append(wi.text("rules.round_problems.12", cid=cid))
        moves = _get(card, "moves")
        moves = moves if isinstance(moves, list) else []
        if not moves:
            problems.append(wi.text("rules.round_problems.13", cid=cid))
        for move in moves:
            mover = _get(move, "role")
            if isinstance(mover, (list, dict)) or mover not in role_ids:
                problems.append(wi.text("rules.round_problems.14", cid=cid, text_of=text_of(_get(move, 'role'))))
        changes = _get(card, "changes")
        if not isinstance(changes, dict):
            problems.append(wi.text("rules.round_problems.15", cid=cid))
        else:
            movers = {_get(move, "role") for move in moves if not isinstance(_get(move, "role"), (list, dict))}
            # What the roles making a move may change: a setting, and for a per-object one which objects.
            levers: dict[str, set[str]] = {}
            for role in roles:
                if role["id"] in movers:
                    for lever in role.get("levers") or []:
                        keys = levers.setdefault(lever["param"], set())
                        for key in lever.get("keys") or ["*"]:
                            keys.add(text_of(key))
            for name, value in changes.items():
                problem = value_problem(setup, name, value)
                param = setup.params.get(name)
                if problem:
                    problems.append(wi.text("rules.round_problems.16", cid=cid, problem=problem))
                elif name in setup.locked:
                    problems.append(wi.text("rules.round_problems.17", cid=cid, name=name))
                elif name not in levers:
                    shown = sorted(movers, key=text_of)
                    problems.append(
                        wi.text("rules.round_problems.18", cid=cid, name=name, js_json=js_json(shown))
                    )
                elif param and param.get("type") == "per_object" and "*" not in levers[name]:
                    options = param.get("options") or []
                    unchanged = options[0] if options else None
                    bad = [key for key, way in value.items() if key not in levers[name] and way != unchanged]
                    if bad:
                        problems.append(wi.text("rules.round_problems.19", cid=cid, name=name, js_json=js_json(bad)))
        problems.extend(_why_problems(setup, wi.text("rules.round_problems.20", cid=cid), _get(card, "why")))
        problems.extend(_needs_problems(setup, cid, _get(card, "needs"), named))
        problems.extend(
            _fees_problems(record, cid, _get(card, "fees"), {text_of(_get(move, "role")) for move in moves})
        )
    if abs(total - 1) > 0.02:
        problems.append(wi.text("rules.round_problems.21", total=total))
    return problems


def _needs_problems(setup: GameSetup, cid: str, needs: Any, named: dict[str, str]) -> list[str]:
    """Problems in a card's needs: each a setting the model lacks, named as other cards name it."""
    if needs is MISSING:
        return []
    if not isinstance(needs, list):
        return [wi.text("rules.needs_problems.1", cid=cid)]
    problems: list[str] = []
    for need in needs:
        name = text_of(_nn(_get(need, "name"), ""))
        where = wi.text("rules.needs_problems.2", cid=cid, v=name or text_of(_nn(_get(need, 'what'), '')))
        if not _NAME.fullmatch(name):
            problems.append(wi.text("rules.needs_problems.3", where=where))
        elif name in setup.params:
            problems.append(wi.text("rules.needs_problems.4", where=where, name=name))
        label, what = _get(need, "label"), _get(need, "what")
        if not isinstance(label, str) or not label.strip():
            problems.append(wi.text("rules.needs_problems.5", where=where))
        if not isinstance(what, str) or not what.strip():
            problems.append(wi.text("rules.needs_problems.6", where=where))
        kind = text_of(_nn(_get(need, "type"), ""))
        if kind not in NEED_TYPES:
            problems.append(wi.text("rules.needs_problems.7", where=where, joined=wi.text("spec.describe_path.5").join(NEED_TYPES)))
        elif _NAME.fullmatch(name):
            before = named.get(name)
            if before and before != kind:
                problems.append(wi.text("rules.needs_problems.8", where=where, name=name, before=before))
            else:
                named[name] = kind
        step = _get(need, "step")
        if step is not MISSING and text_of(step) not in setup.order:
            steps = wi.text("spec.describe_path.5").join(s for s in setup.order if s != "factors")
            problems.append(wi.text("rules.needs_problems.9", where=where, steps=steps))
        keys = _get(need, "keys")
        unseen = [k for k in (keys if isinstance(keys, list) else []) if text_of(k).strip() not in setup.seen]
        if unseen:
            problems.append(wi.text("rules.needs_problems.10", where=where, js_json=js_json(unseen)))
    return problems


def _fees_problems(record: dict, cid: str, fees: Any, movers: set[str]) -> list[str]:
    """Problems in a card's fees: each paid to a side making a move, as a share of its own figure."""
    if fees is MISSING:
        return []
    if not isinstance(fees, list):
        return [wi.text("rules.fees_problems.1", cid=cid)]
    problems: list[str] = []
    paid: set[str] = set()
    sides = list(record["roleAt"])
    for fee in fees:
        role = text_of(_nn(_get(fee, "role"), ""))
        where = wi.text("rules.fees_problems.2", cid=cid, role=role)
        at = record["roleAt"].get(role)
        if not at:
            problems.append(wi.text("rules.fees_problems.3", where=where, joined=wi.text("spec.describe_path.5").join(sides)))
        elif at.get("unit") != record["base"].get("unit"):
            problems.append(
                wi.text("rules.fees_problems.5", where=where, v=at.get('unit') or wi.text("rules.fees_problems.4"), v2=record['base'].get('unit') or wi.text("rules.fees_problems.4"))
            )
        if role not in movers:
            problems.append(wi.text("rules.fees_problems.6", where=where))
        if role in paid:
            problems.append(wi.text("rules.fees_problems.7", where=where))
        paid.add(role)
        rate = _get(fee, "rate")
        if not _is_num(rate) or not (0 <= rate <= 100):
            problems.append(wi.text("rules.fees_problems.8", where=where))
        label = _get(fee, "label")
        if not isinstance(label, str) or not label.strip():
            problems.append(wi.text("rules.fees_problems.9", where=where))
    return problems


# ---- figures ------------------------------------------------------------------


def fees_at(record: dict, cid: str) -> dict:
    """What a card's path pays on top: each side's rate as the last card on the path to set it has
    it, of the side's figure on this card; and what the card's figure comes to once that is paid.
    Returns {"fees": [...with base and amount], "total", "net"}."""
    card = record["cards"].get(cid)
    if not card:
        return {"fees": [], "total": 0, "net": record["base"]["value"] if cid == "root" else None}
    rates: dict[str, dict] = {}
    for at in path_to(record["cards"], cid):
        for fee in record["cards"].get(at, {}).get("fees") or []:
            rates[fee["role"]] = fee
    fees = []
    for fee in rates.values():
        if fee["rate"] > 0:
            base = (card.get("figs") or {}).get(fee["role"], 0)
            fees.append({**fee, "base": base, "amount": base * fee["rate"] / 100})
    total = sum(fee["amount"] for fee in fees)
    value = card.get("value")
    # A yes or no is not paid out of: it stays what it is.
    net = value if value is None or isinstance(value, bool) else value - total
    return {"fees": fees, "total": total, "net": net}


def limits_at(record: dict, cid: str) -> list[dict]:
    """Each limit the user set, as a card or the start ("root") stands against it; none without limits.
    Each is {"limit", "value", "held", "side", "by"}."""
    limits = (record.get("roles") or {}).get("limits") or []
    if not limits:
        return []
    at = fees_at(record, cid)
    out = []
    for limit in limits:
        value = max([0, *(fee["rate"] for fee in at["fees"])]) if limit["of"] == "fee" else at["net"]
        if value is None or isinstance(value, bool):
            continue
        above = math.inf if limit.get("min") is None else value - limit["min"]
        below = math.inf if limit.get("max") is None else limit["max"] - value
        room = min(above, below)
        out.append(
            {"limit": limit, "value": value, "held": room >= -1e-6, "side": "min" if above <= below else "max", "by": abs(room)}
        )
    return out


def scenario_fees_at(fees: list[dict], result: dict) -> dict:
    """What a scenario opened from an impact card pays on top, worked out from what the scenario
    comes to now: each fee's rate of its objects' total at its step."""
    objects = objects_of(result)
    out = []
    for fee in fees:
        base = sum(objects.get(fee["step"], {}).get(key, {}).get("value", 0) for key in fee["keys"])
        out.append({**fee, "base": base, "amount": base * fee["rate"] / 100})
    return {"fees": out, "total": sum(fee["amount"] for fee in out)}


def net_of(record: dict, cid: str) -> float | None:
    """What a card comes to once its path's fees are paid; the start's figure for "root"."""
    return fees_at(record, cid)["net"]


def needs_of(record: dict) -> list[dict]:
    """The cards' needs by setting, the most asked for first."""
    out: dict[str, dict] = {}
    for rnd in record["rounds"]:
        for cid in rnd["cards"]:
            for need in record["cards"].get(cid, {}).get("needs") or []:
                # A need kept before needs had a name goes by its words.
                name = need.get("name") or need.get("what")
                if not name:
                    continue
                if name not in out:
                    out[name] = {
                        "name": name,
                        "label": need.get("label") or need.get("what"),
                        **({"type": need["type"]} if need.get("type") else {}),
                        **({"step": need["step"]} if need.get("step") else {}),
                        **({"unit": need["unit"]} if need.get("unit") else {}),
                        "keys": [],
                        "cards": [],
                    }
                item = out[name]
                for key in need.get("keys") or []:
                    if key not in item["keys"]:
                        item["keys"].append(key)
                item["cards"].append(
                    {
                        "id": cid,
                        "what": need.get("what"),
                        **({"why": need["why"]} if need.get("why") else {}),
                        **({"value": need["value"]} if need.get("value") is not None else {}),
                    }
                )
    return sorted(out.values(), key=lambda item: -len(item["cards"]))


def path_to(cards: dict, cid: str) -> list[str]:
    """The cards from the first round down to `cid`."""
    path: list[str] = []
    at: str | None = cid
    while at and at != "root" and at in cards and at not in path:
        path.insert(0, at)
        at = cards[at].get("parent")
    return path


def stack_values(setup: GameSetup, cards: dict, path: list[str], last: dict | None = None) -> dict:
    """Every setting a card stands for: the scenario's, with the changes of each card along its path."""
    values = copy.deepcopy(setup.values)
    changes = [*(cards.get(cid, {}).get("changes") or {} for cid in path), *([last] if last else [])]
    for change in changes:
        for name, value in change.items():
            param = setup.params.get(name)
            if param and param.get("type") == "per_object" and isinstance(value, dict):
                current = values.get(name)
                values[name] = {**(current if isinstance(current, dict) else {}), **value}
            else:
                values[name] = value
    return values


def changed_objects(setup: GameSetup, result: dict) -> list[dict]:
    """The objects a result works out differently from the scenario's, in the path's order."""
    now = objects_of(result)
    out: list[dict] = []
    keys: set[str] = set()
    for step in setup.order:
        for key, before in setup.base_objects.get(step, {}).items():
            after = now.get(step, {}).get(key, {}).get("value", 0)
            if abs(after - before["value"]) > 1e-6 and key not in keys:
                keys.add(key)
                out.append(
                    {
                        "key": key,
                        "name": before["name"],
                        "step": step,
                        "before": before["value"],
                        "after": after,
                        **({"unit": before["unit"]} if before.get("unit") else {}),
                    }
                )
    return out[:CHANGED_MAX]


def role_at_of(setup: GameSetup, roles: list[dict]) -> dict[str, dict]:
    """Where each party's own figure is read: the step its levers act on among those it covers, else
    the covered step nearest the conclusion; its figure is the sum of the objects it covers there."""
    out: dict[str, dict] = {}

    def rank(step: str) -> int:
        return setup.order.index(step) if step in setup.order else 99

    for role in roles:
        covers = role.get("covers") or []
        if role.get("kind") != "party" or not covers:
            continue
        steps = sorted(dict.fromkeys(cover["step"] for cover in covers), key=rank)
        lever_steps = [
            at
            for at in ((setup.params.get(lever["param"]) or {}).get("at") for lever in role.get("levers") or [])
            if at and at in steps
        ]
        plain = [step for step in steps if step != "factors"]
        step = lever_steps[0] if lever_steps else plain[-1] if plain else steps[-1]
        keys = [text_of(cover["key"]) for cover in covers if cover["step"] == step]
        unit = setup.base_objects.get(step, {}).get(keys[0] if keys else "", {}).get("unit")
        out[role["id"]] = {"step": step, "keys": keys, **({"unit": unit} if unit else {})}
    return out


def figs_of(role_at: dict[str, dict], objects: ObjectsAt) -> dict[str, float]:
    return {
        rid: sum(objects.get(at["step"], {}).get(key, {}).get("value", 0) for key in at["keys"])
        for rid, at in role_at.items()
    }


def names_of(*results: dict) -> dict[str, str]:
    """Object code → name, from every result given."""
    names: dict[str, str] = {}
    for result in results:
        for objects in objects_of(result).values():
            for key, item in objects.items():
                if item.get("name") and key not in names:
                    names[key] = item["name"]
    return names


# ---- the tree -----------------------------------------------------------------


def kids_of(record: dict, cid: str) -> list[str]:
    """The cards following `cid`, in the order they were handed in."""
    return [c for rnd in record["rounds"] for c in rnd["cards"] if record["cards"].get(c, {}).get("parent") == cid]


def joint_p(cards: dict, cid: str) -> float:
    """How likely the whole path down to a card is."""
    p = 1.0
    for at in path_to(cards, cid):
        p *= cards.get(at, {}).get("p", 1)
    return p


def likeliest(cards: dict, ids: list[str]) -> str | None:
    """The likeliest card of a few, the first of equals."""
    best: str | None = None
    for cid in ids:
        if best is None or cards.get(cid, {}).get("p", 0) > cards.get(best, {}).get("p", 0):
            best = cid
    return best


def extend_path(record: dict, path: list[str]) -> list[str]:
    """A path carried on down from `path` to the end: at each card, the one followed further if one
    was, else the likeliest."""
    out = list(path)
    kids = kids_of(record, out[-1] if out else "root")
    while kids:
        grown = [cid for cid in kids if kids_of(record, cid)]
        nxt = likeliest(record["cards"], grown or kids)
        out.append(nxt)  # type: ignore[arg-type]
        kids = kids_of(record, nxt)  # type: ignore[arg-type]
    return out


def branch_at(record: dict, path: list[str], rnd: int) -> dict:
    """What a round's column shows: the cards played after the path's card in the round before; the
    rest of the round, under that round's other cards, folds into one line that opens the likeliest."""
    after = "root" if rnd == 1 else path[rnd - 2] if 0 <= rnd - 2 < len(path) else None
    ids = [cid for cid in kids_of(record, after) if record["cards"].get(cid, {}).get("round") == rnd] if after else []
    folded = [cid for cid, card in record["cards"].items() if card["round"] == rnd and cid not in ids]
    opened: str | None = None
    for cid in folded:
        if opened is None or joint_p(record["cards"], cid) > joint_p(record["cards"], opened):
            opened = cid
    return {"after": after, "ids": ids, "folded": folded, "open": opened}


def leaves_of(record: dict) -> list[dict]:
    """The cards with none after them, the likeliest whole path first."""
    leaves = [
        {"id": cid, "p": joint_p(record["cards"], cid)} for cid in record["cards"] if not kids_of(record, cid)
    ]
    return sorted(leaves, key=lambda leaf: -leaf["p"])
