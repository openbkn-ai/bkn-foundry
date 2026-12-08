"""Playing a game with the AI.

The AI has three tools and answers through them only: read_data (a read-only
Cypher query, to find a party or a reason), set_roles (once, before the first
round) and submit_round (a round's impact cards). Each submission is checked
(see rules.py) and sent back with what is wrong; a round that passes is worked
out with the what-if's model, card by card, and its figures go back to the AI,
with the card the next round follows (the likeliest). The record is handed out
after each change, so the page shows the game as it is played.

The record is the page's own JSON (camelCase), and one dict is changed in place:
the page stores and renders what is handed out unchanged.
"""

from __future__ import annotations

import asyncio
import copy
import time
from typing import Any

from app.core.whatif import spec
from app.core.whatif.compute import SandboxError, cypher, run_script
from app.core.whatif.game import rules
from app.core.whatif.game.rules import (
    NEED_TYPES,
    Expect,
    GameSetup,
    js_json,
    text_of,
)
from app.core.whatif.loop import Hooks, LoopStopped, Refused, Tool, run_loop
from app.core.whatif.stage import Stage, StageFailed
from app.commons.i18n import whatif as wi

# Times the AI may read; every read shows it this many rows.
READS_MAX = 8
READ_ROWS = 30
# Times the AI may be sent back in all, before the game stops.
REJECTS_MAX = 12
# Times the loop is started again when the AI stops before it is done.
RESTARTS_MAX = 2


def _theme_text(record: dict, round_no: int) -> str:
    """What the round to hand in was set out to cover, said with the ask for it."""
    theme = rules.planned_theme(record, round_no)
    return wi.text("game.round_theme", round=round_no, theme=theme) if theme else ""


def num(value: Any) -> str:
    """A number as the page shows it: thousands grouped, at most two decimals; a yes or no as such."""
    if isinstance(value, bool):
        return spec.value_text(value, None)
    if isinstance(value, (int, float)):
        text = f"{value:,.2f}"
        if "." in text:
            text = text.rstrip("0").rstrip(".")
        return "0" if text == "-0" else text
    return "" if value is None else text_of(value)


def _param_text(setup: GameSetup, param: dict) -> str:
    current = setup.values.get(param["name"])
    text = wi.text("game.param_text.1", name=param['name'], label=param['label'], type=param['type'], js_json=js_json(param.get('default') if current is None else current))
    if param.get("at"):
        text += wi.text("game.param_text.2", at=param['at'])
    if param["type"] == "number":
        low, high = param.get("min"), param.get("max")
        text += wi.text("game.param_text.3", value='—' if low is None else text_of(low), value2='—' if high is None else text_of(high), v=param.get('unit') or '')
    if param.get("options"):
        text += wi.text("game.param_text.4", js_json=js_json(param['options']))
    if param.get("hint"):
        text += wi.text("game.param_text.5", hint=param['hint'])
    if param["name"] in setup.locked:
        text += wi.text("game.param_text.6", at=param['at'])
    if param["type"] == "per_object":
        objects = setup.base_objects.get(param.get("at") or "", {})
        text += wi.text("game.param_text.8", at=param.get('at'), v=wi.text("spec.describe_kn.1").join(f'{k} {v['name']}' for k, v in objects.items()) or wi.text("game.param_text.7"))
    return text


def _objects_text(setup: GameSetup, param: dict) -> str:
    """The objects the game is played for: how many, never a setting any side changes."""
    bound = setup.values.get(param["name"])
    return wi.text("game.objects_text", label=param["label"], count=len(bound) if isinstance(bound, list) else 0)


def _setting_text(setup: GameSetup, param: dict) -> str:
    """A setting of the starting scenario as people read it: its label and its value, with each
    object a per-object setting names by name."""
    value = setup.values.get(param["name"])
    if isinstance(value, dict):
        objects = setup.base_objects.get(param.get("at") or "", {})
        shown = wi.text("spec.describe_kn.1").join(
            wi.text("game.setting.object", name=(objects.get(key) or {}).get("name") or key, key=key, way=text_of(way))
            for key, way in value.items()
        )
    elif isinstance(value, bool):
        shown = spec.value_text(value)
    elif isinstance(value, (int, float)):
        shown = f"{num(value)} {param.get('unit') or ''}".strip()
    else:
        shown = "" if value is None else text_of(value).strip()
    return wi.text("game.setting.1", label=param["label"], value=shown or wi.text("game.setting.none"))


def _result_text(result: dict) -> str:
    head = result["headline"]
    factors = result["factors"]
    lines = [
        wi.text("game.result_text.1", v=result.get('summary') or ''),
        wi.text("game.result_text.2", label=head['label'], num=num(head['value']), v=head.get('unit') or ''),
        wi.text("game.result_text.3", joined=wi.text("spec.describe_kn.1").join(f'{f['label']} {num(f['value'])}{f.get('unit') or ''}' for f in result.get('figures') or [])),
        wi.text("game.result_text.4", label=factors['label'], joined=wi.text("spec.describe_kn.1").join(f'{r['name']} {num(r['value'])}' for r in factors['rows'][:12])),
    ]
    for sid, step in (result.get("steps") or {}).items():
        items = wi.text("spec.describe_kn.1").join(
            f"{'' if item.get('key') is None else text_of(item['key'])} {item.get('name')} {num(item.get('value'))}"
            for item in (step.get("items") or [])[:12]
        )
        lines.append(
            wi.text("game.result_text.6", sid=sid, num=num(step.get('value')), v=step.get('unit') or '', v2=step.get('note') or '', value=wi.text("game.result_text.5", items=items) if items else '')
        )
    return "\n".join(lines)


def model_text(setup: GameSetup, kn: dict) -> str:
    """The dynamic part of the message: the model, the starting scenario and what it came to, and the network.
    The scenario is told by the settings' labels, for the AI to write of them in business words; the objects
    the game is played for are a line of their own, not a setting."""
    model = setup.model
    steps = (model.get("path") or {}).get("steps") or []
    settings = [p for p in model["params"] if p["name"] not in setup.fixed]
    fixed = [p for p in model["params"] if p["name"] in setup.fixed]
    params = [*(_param_text(setup, p) for p in settings), *(_objects_text(setup, p) for p in fixed)]
    yes_no = wi.text("game.model_text.yes_no") if isinstance(setup.base["headline"]["value"], bool) else ""
    return yes_no + wi.text("game.model_text.2", question=model.get('question'), joined=chr(10).join(params), joined2=chr(10).join(wi.text("game.model_text.1", id=s['id'], label=s['label'], does=s['does'], value=wi.text("spec.describe_path.4") if s.get('optional') else '') for s in steps), joined3=chr(10).join(f'- {item}' for item in model.get('assumptions') or []), setting=chr(10).join(_setting_text(setup, p) for p in settings) or wi.text("game.setting.none"), _result_text=_result_text(setup.base), describe_kn=spec.describe_kn(kn))


def _figs_text(record: dict) -> str:
    """Each party's own figure at the start, as the page reads it: what a fee is a share of."""
    figs = [
        wi.text("game.figs_text.1", rid=rid, num=num(record['baseFigs'].get(rid, 0)), v=at.get('unit') or '', step=at['step'], len=len(at['keys']))
        for rid, at in record["roleAt"].items()
    ]
    return wi.text("game.figs_text.2", joined=wi.text("spec.describe_kn.1").join(figs)) if figs else wi.text("game.figs_text.3")


def _fee_text(record: dict, cid: str) -> str:
    """A card's fees as its path comes to them, and its figure once they are paid; "" with none."""
    at = rules.fees_at(record, cid)
    if not at["fees"] or at["net"] is None:
        return ""
    paid = wi.text("spec.describe_path.5").join(
        wi.text("game.fee_text.1", label=f['label'], num=num(f['amount']), role=f['role'], text_of=text_of(f['rate']), num2=num(f['base'])) for f in at["fees"]
    )
    return wi.text("game.fee_text.2", paid=paid, num=num(at['total']), num2=num(at['net']))


def _limit_text(record: dict, cid: str) -> str:
    """The user's limits a card does not keep to, as the page checks them; "" when it keeps to them all."""
    missed = [check for check in rules.limits_at(record, cid) if not check["held"]]
    if not missed:
        return ""
    parts = [
        wi.text("game.limit_text.1", label=c['limit']['label'], text_of=text_of(c['value']))
        if c["limit"]["of"] == "fee"
        else wi.text("game.limit_text.4", label=c['limit']['label'], value=wi.text("game.limit_text.2") if c['side'] == 'min' else wi.text("game.limit_text.3"), num=num(c['by']))
        for c in missed
    ]
    return wi.text("game.limit_text.5", joined=wi.text("spec.describe_path.5").join(parts))


def state_text(setup: GameSetup, record: dict, expect: Expect | None) -> str:
    """Where the game has got to, for the AI to carry on from in a new conversation."""
    lines: list[str] = []
    if record.get("roles"):
        lines.append(wi.text("game.state_text.1", js_json=js_json(record['roles'])))
        lines.append(_figs_text(record))
    for rnd in record["rounds"]:
        lines.append(wi.text("game.state_text.2", round=rnd['round'], from2=rnd['from'], to=rnd['to'], theme=rnd['theme'], parent=rnd['parent']))
        for cid in rnd["cards"]:
            card = record["cards"].get(cid)
            if not card:
                continue
            moves = wi.text("spec.describe_kn.1").join(f"{m['role']} {m['text']}" for m in card["moves"])
            fees = wi.text("game.state_text.3", js_json=js_json(card['fees'])) if card.get("fees") else ""
            worked = wi.text("game.state_text.4") if card.get("value") is None else f"{setup.base['headline']['label']} {num(card['value'])}"
            lines.append(
                wi.text("game.state_text.5", cid=cid, title=card['title'], text_of=text_of(card['p']), moves=moves, js_json=js_json(card['changes']), fees=fees, worked=worked, _fee_text=_fee_text(record, cid), _limit_text=_limit_text(record, cid))
            )
    needs = rules.needs_of(record)
    if needs:
        lines.append(
            wi.text("game.state_text.6")
            + wi.text("spec.describe_kn.1").join(wi.text("game.state_text.7", name=n['name'], label=n['label'], v=n.get('type') or 'undefined') for n in needs)
        )
    if expect:
        titles = " → ".join(text_of(record["cards"].get(cid, {}).get("title")) for cid in rules.path_to(record["cards"], expect.parent))
        lines.append(
            wi.text("game.state_text.8", round=expect.round, parent=expect.parent, titles=titles, after=expect.after)
            + _theme_text(record, expect.round)
        )
    return "\n".join(lines)


def _needs_in(needs: Any) -> list[dict]:
    """A card's needs as handed in (checked already): the fields a need has, and no others."""
    if not isinstance(needs, list):
        return []
    out = []
    for need in needs:
        if not isinstance(need, dict) or not isinstance(need.get("name"), str) or not isinstance(need.get("what"), str):
            continue
        keys = need.get("keys")
        out.append(
            {
                "name": need["name"],
                "label": text_of(need["label"] if need.get("label") is not None else need["name"]),
                "type": need.get("type") or "number",
                **({"step": text_of(need["step"])} if need.get("step") else {}),
                **({"unit": text_of(need["unit"])} if need.get("unit") else {}),
                **({"keys": [text_of(k) for k in keys]} if isinstance(keys, list) and keys else {}),
                **({"value": need["value"]} if need.get("value") is not None else {}),
                "what": need["what"],
                **({"why": text_of(need["why"])} if need.get("why") else {}),
            }
        )
    return out


def _fees_in(fees: Any) -> list[dict]:
    """A card's fees as handed in (checked already): the fields a fee has, and no others."""
    if not isinstance(fees, list):
        return []
    return [
        {"role": fee["role"], "rate": fee["rate"], "label": text_of(_label(fee)).strip()}
        for fee in fees
        if isinstance(fee, dict) and isinstance(fee.get("role"), str) and rules._is_num(fee.get("rate"))
    ]


def _label(fee: dict) -> Any:
    return "" if fee.get("label") is None else fee["label"]


def new_record(setup: GameSetup, question: str, model_name: str, today: str) -> dict:
    """A new game's record, before the AI's first move."""
    return {
        "question": question,
        "modelName": model_name,
        "status": "running",
        "startedAt": int(time.time() * 1000),
        "elapsedMs": 0,
        "today": today,
        "base": dict(setup.base["headline"]),
        "values": setup.values,
        "roleAt": {},
        "baseFigs": {},
        "rounds": [],
        "cards": {},
        "names": rules.names_of(setup.base),
        "stats": {"calls": 0, "inputTokens": 0, "outputTokens": 0, "reads": 0},
        "rejects": [],
        "log": [],
    }


def _why() -> dict:
    return {
        "type": "object",
        "properties": {
            "ref": {"type": "string", "description": wi.text("game.WHY.1")},
            "text": {"type": "string"},
            "ai": {"type": "string", "description": wi.text("game.WHY.2")},
        },
    }

def _roles_schema() -> dict:
    return {
        "type": "object",
        "required": ["basis", "settled", "roles", "rest"],
        "properties": {
            "basis": {"type": "string", "description": wi.text("game.ROLES_SCHEMA.1")},
            "settled": spec.settled_schema(wi.text("game.ROLES_SCHEMA.settled")),
            "roles": {
                "type": "array",
                "items": {
                    "type": "object",
                    "required": ["id", "name", "kind", "goal"],
                    "properties": {
                        "id": {"type": "string"},
                        "name": {"type": "string"},
                        "kind": {"type": "string", "enum": ["self", "party", "external"]},
                        "object": {"type": "object", "properties": {"type": {"type": "string"}, "key": {"type": "string"}}},
                        "covers": {
                            "type": "array",
                            "items": {
                                "type": "object",
                                "properties": {"step": {"type": "string"}, "key": {"type": "string"}},
                                "required": ["step", "key"],
                            },
                        },
                        "levers": {
                            "type": "array",
                            "description": wi.text("game.ROLES_SCHEMA.2"),
                            "items": {
                                "type": "object",
                                "required": ["param"],
                                "properties": {
                                    "param": {"type": "string"},
                                    "keys": {"type": "array", "items": {"type": "string"}, "description": wi.text("game.ROLES_SCHEMA.3")},
                                },
                            },
                        },
                        "goal": {"type": "string"},
                        "traits": {"type": "object", "additionalProperties": {"type": "string"}},
                        "why": {"type": "array", "items": _why()},
                    },
                },
            },
            "rest": {"type": "string"},
            "rounds": {
                "type": "array",
                "items": {"type": "string"},
                "description": wi.text("game.ROLES_SCHEMA.rounds", ROUNDS=rules.ROUNDS, ROUNDS_MAX=rules.ROUNDS_MAX),
            },
            "limits": {
                "type": "array",
                "description": wi.text("game.ROLES_SCHEMA.4"),
                "items": {
                    "type": "object",
                    "required": ["label", "of"],
                    "properties": {
                        "label": {"type": "string", "description": wi.text("game.ROLES_SCHEMA.5")},
                        "of": {"type": "string", "enum": ["figure", "fee"], "description": wi.text("game.ROLES_SCHEMA.6")},
                        "min": {"type": "number"},
                        "max": {"type": "number"},
                    },
                },
            },
        },
    }

def _round_schema() -> dict:
    return {
        "type": "object",
        "required": ["round", "label", "from", "to", "theme", "parent", "cards"],
        "properties": {
            "round": {"type": "integer"},
            "label": {"type": "string"},
            "from": {"type": "string", "description": "YYYY-MM-DD"},
            "to": {"type": "string", "description": "YYYY-MM-DD"},
            "theme": {"type": "string"},
            "parent": {"type": "string"},
            "cards": {
                "type": "array",
                "items": {
                    "type": "object",
                    "required": ["id", "title", "p", "moves", "changes", "why"],
                    "properties": {
                        "id": {"type": "string"},
                        "title": {"type": "string", "description": wi.text("game.ROUND_SCHEMA.1")},
                        "p": {"type": "number"},
                        "moves": {
                            "type": "array",
                            "items": {
                                "type": "object",
                                "properties": {"role": {"type": "string"}, "text": {"type": "string"}},
                                "required": ["role", "text"],
                            },
                        },
                        "changes": {"type": "object", "description": wi.text("game.ROUND_SCHEMA.2")},
                        "needs": {
                            "type": "array",
                            "description": wi.text("game.ROUND_SCHEMA.3"),
                            "items": {
                                "type": "object",
                                "properties": {
                                    "name": {"type": "string", "description": wi.text("game.ROUND_SCHEMA.4")},
                                    "label": {"type": "string"},
                                    "type": {"type": "string", "enum": list(NEED_TYPES)},
                                    "step": {"type": "string", "description": wi.text("game.ROUND_SCHEMA.5")},
                                    "unit": {"type": "string"},
                                    "keys": {"type": "array", "items": {"type": "string"}, "description": wi.text("game.ROUND_SCHEMA.6")},
                                    "value": {"description": wi.text("game.ROUND_SCHEMA.7")},
                                    "what": {"type": "string", "description": wi.text("game.ROUND_SCHEMA.8")},
                                    "why": {"type": "string"},
                                },
                                "required": ["name", "label", "type", "what"],
                            },
                        },
                        "fees": {
                            "type": "array",
                            "description": wi.text("game.ROUND_SCHEMA.9"),
                            "items": {
                                "type": "object",
                                "properties": {
                                    "role": {"type": "string", "description": wi.text("game.ROUND_SCHEMA.10")},
                                    "rate": {"type": "number", "description": wi.text("game.ROUND_SCHEMA.11")},
                                    "label": {"type": "string", "description": wi.text("game.ROUND_SCHEMA.12")},
                                },
                                "required": ["role", "rate", "label"],
                            },
                        },
                        "why": {"type": "array", "items": _why()},
                    },
                },
            },
        },
    }


async def play_game(
    stage: Stage,
    *,
    kn: dict,
    model: dict,
    values: dict,
    base: dict,
    data: dict,
    question: str,
    today: str,
    record: dict | None = None,
    grow: str | None = None,
) -> dict:
    """Plays the game, or goes on with `record`, or plays one round on from its card `grow`; the
    record as it ends. StageFailed when there is no one to play, or no round after `grow`. A
    conclusion that is a yes or no is played as well: a card tells whether it turns it over, and
    nothing paid is taken off it."""
    setup = rules.setup_of(model, spec.values_for(model["params"], values), base["result"], data)
    if record is None:
        if not setup.base_objects:
            raise StageFailed(wi.text("game.play_game.1"))
        record = new_record(setup, question, stage.model_name, today)
    else:
        record = copy.deepcopy(record)
    record["status"] = "running"
    record.pop("error", None)
    record.pop("stuck", None)
    progress = stage.progress
    started = time.time() * 1000 - record["elapsedMs"]

    def put(**fields: Any) -> None:
        record.update(fields)
        record["elapsedMs"] = int(time.time() * 1000 - started)
        progress.set(record=record)

    def log(entry: dict) -> None:
        put(log=[*record["log"], {**entry, "at": int(time.time() * 1000 - started)}])

    # What the AI may name: the model's rows and the scenario's result, what it reads, and the earlier rounds' words.
    rules.see(setup.seen, record.get("roles"))

    def last_to(parent: str) -> str:
        """When the round a card was played in ends."""
        card = record["cards"].get(parent)
        rnd = next((r for r in record["rounds"] if card and r["round"] == card["round"] and parent in r["cards"]), None)
        return rnd["to"] if rnd else record["today"]

    # The round the page waits for, kept with the record for the page to show where the game is.
    expect: Expect | None = None

    def wait(nxt: Expect | None) -> None:
        nonlocal expect
        expect = nxt
        if nxt:
            put(next={"round": nxt.round, "parent": nxt.parent})
        else:
            record.pop("next", None)
            put()

    if grow:
        card = record["cards"].get(grow) if record.get("roles") else None
        if not card or card["round"] >= rules.rounds_of(record):
            raise StageFailed(wi.text("game.grow.last_round"))
        wait(Expect(card["round"] + 1, grow, last_to(grow)))
    elif record.get("roles"):
        # Going on, from the end of the path followed furthest: the likeliest.
        path = rules.extend_path(record, [])
        card = record["cards"].get(path[-1]) if path else None
        if not card:
            wait(Expect(1, "root", record["today"]))
        elif card["round"] < rules.rounds_of(record):
            wait(Expect(card["round"] + 1, card["id"], last_to(card["id"])))
        else:
            wait(None)
    else:
        put(next={"round": 0, "parent": "root"})
    finished = expect is None and bool(record.get("roles"))
    # Why no side is left to answer the change, when the AI finds so before setting the roles:
    # the game ends there, with nothing played.
    declined: str | None = None

    async def work_out(card: dict) -> dict:
        try:
            run = await run_script(stage.caller, model["code"], data, card["values"])
        except Exception as error:  # a card that cannot be worked out is shown with why, the round goes on
            return {**card, "error": str(error)}
        objects = rules.objects_of(run["result"])
        return {
            **card,
            "value": run["result"]["headline"]["value"],
            "figs": rules.figs_of(record["roleAt"], objects),
            "changed": rules.changed_objects(setup, run["result"]),
        }

    async def accept(args: dict) -> str:
        nonlocal finished
        rnd = {
            "round": args["round"],
            "label": text_of(args["label"] if args.get("label") is not None else wi.text("game.play_game.2", round=args['round'])),
            "theme": text_of(args["theme"] if args.get("theme") is not None else ""),
            "from": args["from"],
            "to": args["to"],
            "parent": args["parent"],
            "cards": [card["id"] for card in args["cards"]],
        }
        parent_path = rules.path_to(record["cards"], args["parent"])
        raws = args["cards"]
        cards = await asyncio.gather(
            *(
                work_out(
                    {
                        "id": raw["id"],
                        "round": args["round"],
                        "parent": args["parent"],
                        "title": raw["title"],
                        "p": raw["p"],
                        "moves": raw["moves"],
                        "changes": raw.get("changes") or {},
                        "needs": _needs_in(raw.get("needs")),
                        **({"fees": _fees_in(raw.get("fees"))} if _fees_in(raw.get("fees")) else {}),
                        "why": raw["why"],
                        "values": rules.stack_values(setup, record["cards"], parent_path, raw.get("changes") or {}),
                    }
                )
                for raw in raws
            )
        )
        names = dict(record["names"])
        for card in cards:
            for item in card.get("changed") or []:
                if not names.get(item["key"]) and item.get("name"):
                    names[item["key"]] = item["name"]
        put(
            rounds=sorted([*record["rounds"], rnd], key=lambda r: r["round"]),
            cards={**record["cards"], **{card["id"]: card for card in cards}},
            names=names,
        )
        rules.see(setup.seen, args)
        log({"kind": "round", "ok": True, "round": args["round"], "count": len(cards)})
        head = setup.base["headline"]
        lines = [wi.text("game.play_game.3", round=args['round'])]
        for card in cards:
            if card.get("value") is None:
                line = wi.text("game.play_game.4", id=card['id'], title=card['title'], v=card.get('error') or '')
            else:
                if isinstance(card["value"], bool) or isinstance(head["value"], bool):
                    same = card["value"] is head["value"]
                    change = wi.text("game.play_game.5") if same else wi.text("game.play_game.flip", was=num(head["value"]))
                else:
                    delta = card["value"] - head["value"]
                    change = wi.text("game.play_game.5") if abs(delta) < 1e-9 else wi.text("game.play_game.8", value=wi.text("game.play_game.6") if delta > 0 else wi.text("game.play_game.7"), num=num(abs(delta)))
                line = wi.text("game.play_game.9", id=card['id'], title=card['title'], label=head['label'], num=num(card['value']), v=head.get('unit') or '', change=change)
                if card.get("changed"):
                    shown = wi.text("spec.describe_kn.1").join(
                        wi.text("game.play_game.10", step=i['step'], v=i.get('name') or i['key'], num=num(i['before']), num2=num(i['after']))
                        for i in card["changed"][:5]
                    )
                    line += wi.text("game.play_game.11", shown=shown)
            line += _fee_text(record, card["id"])
            line += _limit_text(record, card["id"])
            if card["needs"]:
                line += wi.text("game.play_game.12") + wi.text("spec.describe_path.5").join(wi.text("game.play_game.13", name=n['name'], label=n['label']) for n in card["needs"])
            lines.append(line)
        if grow or args["round"] >= rules.rounds_of(record):
            wait(None)
            finished = True
            lines.append(wi.text("game.grow.done") if grow else wi.text("game.play_game.14", ROUNDS=rules.rounds_of(record)))
            return "\n".join(lines)
        best = rules.likeliest(record["cards"], rnd["cards"])
        wait(Expect(args["round"] + 1, best, args["to"]))  # type: ignore[arg-type]
        lines.append(wi.text("game.play_game.15", best=best, v=args['round'] + 1, to=args['to']) + _theme_text(record, args["round"] + 1))
        return "\n".join(lines)

    def send_back(tool: str, problems: list[str], rnd: int | None = None) -> Refused:
        put(rejects=[*record["rejects"], {"tool": tool, "problems": problems, **({"round": rnd} if rnd else {})}])
        log(
            {
                "kind": "roles" if tool == "set_roles" else "round",
                "ok": False,
                **({"round": rnd} if rnd else {}),
                "note": wi.text("spec.describe_kn.1").join(problems[:3]),
            }
        )
        return Refused(wi.text("game.play_game.16") + "\n".join(f"- {p}" for p in problems))

    async def read_data(args: dict) -> str:
        if record["stats"]["reads"] >= READS_MAX:
            return wi.text("game.play_game.17", READS_MAX=READS_MAX)
        put(stats={**record["stats"], "reads": record["stats"]["reads"] + 1})
        purpose = text_of(args["purpose"] if args.get("purpose") is not None else "").strip()
        try:
            sent, capped = spec.limited(text_of(args["query"] if args.get("query") is not None else ""))
            rows, cut = await cypher(stage.caller, kn["id"], sent, stage.parameters)
            if cut or (capped and len(rows) >= spec.ROW_CAP):
                raise ValueError(wi.text("game.play_game.18", len=len(rows)))
            rules.see(setup.seen, rows)
            log({"kind": "read", "ok": True, "text": purpose, "count": len(rows)})
            shown = wi.text("game.play_game.19", READ_ROWS=READ_ROWS) if len(rows) > READ_ROWS else ""
            return wi.text("game.play_game.20", len=len(rows), shown=shown, item=spec.dumps(rows[:READ_ROWS])[:6000])
        except Exception as error:  # the AI reads the reason and tries another query
            message = str(error) or type(error).__name__
            log({"kind": "read", "ok": False, "text": purpose, "note": message[:120]})
            return wi.text("game.play_game.21", item=message[:1200])

    async def set_roles(args: dict) -> str:
        nonlocal declined
        if record.get("roles"):
            return wi.text("game.play_game.22", round=expect.round) if expect else wi.text("game.play_game.23")
        settled = spec.settled_said(args.get("settled"))
        if settled:
            declined = settled
            log({"kind": "roles", "ok": False, "note": settled[:120]})
            return wi.text("game.play_game.settled_ack")
        problems = rules.roles_problems(setup, args)
        if problems:
            raise send_back("set_roles", problems)
        limits = args.get("limits")
        rounds = args.get("rounds")
        roles = {
            "basis": args["basis"],
            "roles": args["roles"],
            **({"rest": args["rest"]} if args.get("rest") else {}),
            **({"rounds": [theme.strip() for theme in rounds]} if rounds else {}),
            **({"limits": [{**limit, "label": limit["label"].strip()} for limit in limits]} if limits else {}),
        }
        role_at = rules.role_at_of(setup, roles["roles"])
        put(roles=roles, roleAt=role_at, baseFigs=rules.figs_of(role_at, setup.base_objects))
        log({"kind": "roles", "ok": True, "count": len(roles["roles"])})
        wait(Expect(1, "root", record["today"]))
        return wi.text("game.play_game.24", _figs_text=_figs_text(record)) + _theme_text(record, 1)

    async def submit_round(args: dict) -> str:
        if not record.get("roles"):
            return wi.text("game.play_game.25")
        if not expect:
            return wi.text("game.play_game.26")
        problems = rules.round_problems(setup, record, expect, args)
        if problems:
            got = args.get("round")
            raise send_back("submit_round", problems, got if rules._is_num(got) else None)
        return await accept(args)

    stuck_rejects = lambda: len(record["rejects"]) >= REJECTS_MAX  # noqa: E731

    def on_call(name: str) -> None:
        put(stats={**record["stats"], "calls": record["stats"]["calls"] + 1})

    tools = [
        Tool(
            name="read_data",
            description=wi.text("game.play_game.27"),
            parameters={
                "type": "object",
                "properties": {
                    "query": {"type": "string"},
                    "purpose": {"type": "string", "description": wi.text("game.play_game.28")},
                },
                "required": ["query", "purpose"],
            },
            run=read_data,
        ),
        Tool(name="set_roles", description=wi.text("game.play_game.29"), parameters=_roles_schema(), run=set_roles),
        Tool(name="submit_round", description=wi.text("game.play_game.30"), parameters=_round_schema(), run=submit_round),
    ]
    hooks = Hooks(on_tokens=lambda total: progress.set(tokens=total), on_call=on_call, on_thought=progress.think)

    failure: str | None = None
    system_message = wi.text("game.play_game.31", today=record['today'], model_text=model_text(setup, kn))
    # Before any side is set, the AI first tells whether any side is left to answer the change.
    if not record.get("roles"):
        system_message += "\n\n" + wi.text("game.settled.texts")
    attempt = 0
    while attempt <= RESTARTS_MAX and not finished and not stuck_rejects() and not declined:
        carry_on = attempt > 0 or bool(grow) or bool(record.get("roles"))
        ask = (
            wi.text("game.play_game.33", question=record['question'], state_text=state_text(setup, record, expect), value='' if record.get('roles') else wi.text("game.play_game.32"))
            if carry_on
            else record["question"]
        )
        try:
            await run_loop(
                model_name=stage.model_name,
                system=stage.system,
                user=wi.text("game.play_game.34", system_message=system_message, ask=ask),
                tools=tools,
                max_steps=stage.max_steps,
                max_output_tokens=stage.max_output_tokens,
                done=lambda: finished or stuck_rejects() or bool(declined),
                hooks=hooks,
            )
        except LoopStopped as error:
            failure = str(error)
            break
        except Exception as error:  # the service failing ends the game with its words, the record is kept
            failure = str(error) or type(error).__name__
            break
        if not finished and not stuck_rejects() and not declined:
            log({"kind": "stalled", "ok": False})
        attempt += 1
    if declined:
        raise StageFailed(wi.text("game.play_game.settled", reason=declined))
    record.pop("next", None)
    if finished:
        put(status="done")
    else:
        put(
            status="failed",
            **({"error": failure} if failure else {"stuck": "rejects" if stuck_rejects() else "unfinished"}),
        )
    return record
