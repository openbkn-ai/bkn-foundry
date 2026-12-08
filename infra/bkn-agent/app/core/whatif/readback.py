"""Reading a model's question for any objects back with other objects put in.

A model for objects keeps its question with what names its objects left open as one
{objects} (its generic), for the page to put in the objects a card is bound to, however
many. What else names them (their count, a word pointing to them, a singular or a
plural) does not change with them, and reads wrong for another number of objects; no
rule of words finds that in every language. So the generic is put in as the page puts
it in, for one object and for several, and a model reads it back on its own, with its
thinking off: for each sentence on its own, it writes how many objects are put in and
the words pointing to them before it says whether the sentence reads well, and one
that does not makes the generic read wrong, however well the others read. It corrects
the generic when one does not. A correction is taken only when it keeps every rule a generic keeps;
else what reads wrong goes back to the AI that built the model. A reading that cannot
be had leaves the generic as it is.

A model built on another in other words than its question (沿用 #2…) has its generic read once more
as the card shows it, on its own (`again`): the person reading the card sees neither the what-if it
was built on nor the words this time, so one that is no question without them (the instruction
itself, kept as the generic) goes back to the AI to be written anew, never corrected by the reader.
It goes back once for each generic: when the same one is handed in again, it is kept (build).

What else of a model the page shows for any objects is read back the same way, line by line, for
a number of objects none of it was written for (read_lines): its path, its parameters' labels and
hints and its definitions, as they stand; and the words its script wrote when it was tried for
other objects (check.swap_problems), for as many as were tried. A line whose words pointing to
the objects do not fit that count ("这两台设备" read for 3, "该球员" read for 4) goes back to the AI
with where it is (miscounted), once, as a doubt does: the reader may be wrong, so it never takes
a round of the checks and is never said with the model.
"""

from __future__ import annotations

import asyncio
import logging
import re
from collections import Counter
from dataclasses import dataclass
from typing import Any, Awaitable, Callable, Iterable, NamedTuple

from app.core import llm
from app.core.whatif import spec
from app.core.whatif.check import PLACES_TOLD, field_name
from app.core.whatif.loop import Refused, Tool, run_loop
from app.commons.i18n import whatif as wi

logger = logging.getLogger(__name__)

# How long a reading may take before the generic is left as it is.
READ_BACK_TIMEOUT_S = 60
# Model replies a reading may take: one answer, and one more when it is refused.
READ_BACK_STEPS = 2
# Output tokens of a reading, given as the model factory otherwise gives about 1023.
READ_BACK_OUTPUT = 4096
# Objects put in for the reading with several of them.
EXAMPLE_MANY = 4
# The counts a model's lines are read for, the first none of it was written for.
LINE_COUNTS = (1, EXAMPLE_MANY, 2, 3)
# What separates the words a reader copies from a line (pointing): a mark, not a word of a language.
POINTING_SEP = "|"
_SPACE = re.compile(r"\s+")


@dataclass(frozen=True)
class Heard:
    """What reading a generic back found: whether every sentence reads well, which one does not
    and why, and the generic corrected; with the sentences read, as they were shown."""

    reads_well: bool
    problem: str = ""
    generic: str | None = None
    shown: str = ""
    # Why the generic, read on its own as the card shows it, is no question by itself (empty when
    # it is one, or was not read that way).
    alone: str = ""


def examples(
    generic: str, params: Any, codes: list, others: list, names: dict[str, str], whole: bool = False
) -> list[tuple[int, str]]:
    """The generic as the page shows it with its values at their defaults, for the first of the
    objects built for (`codes`) and for up to EXAMPLE_MANY of them and of the others found
    (`others`), each with how many there are; by the names `names` gives them (see
    spec.objects_phrase). None when every one is as many as it was built for: it reads as the
    question did, unless the generic is read `whole` (as the card shows it on its own): the first
    is shown all the same."""
    codes = list(codes)
    if not codes:
        return []
    many = list(dict.fromkeys([*codes, *others]))[:EXAMPLE_MANY]
    chosen = [codes[:1], *([many] if len(many) > 1 else [])]
    if not whole and all(len(objects) == len(codes) for objects in chosen):
        return []
    text = spec.fill_values(generic, params)
    return [(len(objects), spec.fill(text, spec.objects_phrase(objects, names))) for objects in chosen]


def _tool(
    run: Callable[[dict], Awaitable[str]], said: dict[str, str], more: dict | None = None, more_required: list[str] | None = None
) -> Tool:
    """The read_back tool: one reading for each sentence or line, its count and the words pointing
    to its objects before its verdict (`said`, their descriptions), and `more` beside them."""
    # Each one's count and the words pointing to its objects come before its verdict: written
    # first, they are what the verdict is on, with the model's thinking off.
    reading = {
        "type": "object",
        "properties": {
            "count": {"type": "integer", "description": said["count"]},
            "pointing": {"type": "string", "description": said["pointing"]},
            "reads_well": {"type": "boolean", "description": said["reads_well"]},
            "problem": {"type": "string", "description": said["problem"]},
        },
        "required": ["count", "pointing", "reads_well"],
    }
    return Tool(
        name="read_back",
        description=wi.text("build.readback.tool"),
        parameters={
            "type": "object",
            "properties": {
                "readings": {"type": "array", "description": wi.text("build.readback.readings"), "items": reading},
                **(more or {}),
            },
            "required": ["readings", *(more_required or [])],
        },
        run=run,
    )


async def _reading(model_name: str, system: str, user: str, tool: Tool, done: Callable[[], bool]) -> None:
    """One reading, with the model's thinking off whatever the run's is, in READ_BACK_STEPS replies
    and READ_BACK_TIMEOUT_S at most."""
    # Thinking would spend the reading's time and output; this task's own setting is changed only.
    token = llm.set_thinking_mode("disabled")
    try:
        async with asyncio.timeout(READ_BACK_TIMEOUT_S):
            await run_loop(
                model_name=model_name,
                system=system,
                user=user,
                tools=[tool],
                max_steps=READ_BACK_STEPS,
                max_output_tokens=READ_BACK_OUTPUT,
                done=done,
            )
    finally:
        llm.reset_thinking_mode(token)


async def read_back(
    model_name: str, question: str, generic: str, shown: list[tuple[int, str]], *, again: bool = False
) -> Heard | None:
    """What a model reading the generic back with the objects of `shown` put in says of it, with
    its thinking off whatever the run's is; with `again` (built on another in other words), also
    whether its first line reads on its own as the card shows it. None when it cannot be had: the
    model fails, stops, gives no answer, or takes more than READ_BACK_TIMEOUT_S."""
    lines = "\n".join(wi.text("build.readback.example", count=count, text=text) for count, text in shown)
    kept: dict[str, Heard] = {}

    async def hand_in(args: dict) -> str:
        # One verdict for each sentence shown, in order, a yes or no; one that reads wrong says why.
        readings = args.get("readings")
        if (
            not isinstance(readings, list)
            or len(readings) != len(shown)
            or not all(spec.is_record(reading) and isinstance(reading.get("reads_well"), bool) for reading in readings)
        ):
            raise Refused(wi.text("build.readback.refused"))
        wrong = [
            (count, reading.get("problem").strip() if isinstance(reading.get("problem"), str) else "")
            for (count, _), reading in zip(shown, readings)
            if not reading["reads_well"]
        ]
        if any(not problem for _, problem in wrong):
            raise Refused(wi.text("build.readback.refused"))
        problem = wi.text("spec.describe_kn.1").join(wi.text("build.readback.wrong", count=count, problem=said) for count, said in wrong)
        fixed = args.get("generic").strip() if isinstance(args.get("generic"), str) else ""
        alone_problem = ""
        if again:
            # No verdict on its own is refused, as one without what reads wrong is.
            alone = args.get("alone")
            if not spec.is_record(alone) or not isinstance(alone.get("stands_alone"), bool):
                raise Refused(wi.text("build.readback.alone_refused"))
            alone_problem = alone.get("problem").strip() if isinstance(alone.get("problem"), str) else ""
            if not alone["stands_alone"] and not alone_problem:
                raise Refused(wi.text("build.readback.alone_refused"))
            if alone["stands_alone"]:
                alone_problem = ""
        kept["heard"] = Heard(not wrong, problem, fixed if wrong and fixed else None, lines, alone_problem)
        return ""

    tool = _tool(
        hand_in,
        {
            "count": wi.text("build.readback.count"),
            "pointing": wi.text("build.readback.pointing"),
            "reads_well": wi.text("build.readback.reads_well"),
            "problem": wi.text("build.readback.problem"),
        },
        {
            **(
                {
                    "alone": {
                        "type": "object",
                        "description": wi.text("build.readback.alone_item"),
                        "properties": {
                            "refers": {"type": "string", "description": wi.text("build.readback.refers")},
                            "stands_alone": {"type": "boolean", "description": wi.text("build.readback.stands_alone")},
                            "problem": {"type": "string", "description": wi.text("build.readback.alone_problem")},
                        },
                        "required": ["refers", "stands_alone"],
                    }
                }
                if again
                else {}
            ),
            "generic": {"type": "string", "description": wi.text("build.readback.generic")},
        },
        ["alone"] if again else None,
    )
    try:
        await _reading(
            model_name,
            wi.text("build.readback.system"),
            wi.text("build.readback.user", question=question, generic=generic, examples=lines)
            + (wi.text("build.readback.alone") if again else ""),
            tool,
            lambda: "heard" in kept,
        )
    except Exception as error:  # the generic is left as it is: a reading is a check, not the build
        logger.warning("[BknAgent] what-if: the question for any objects could not be read back: %r", error)
        return None
    if "heard" not in kept:
        logger.warning("[BknAgent] what-if: the question for any objects was read back with no answer")
    return kept.get("heard")


class Line(NamedTuple):
    """A text of a model as read for `count` objects, with where it is as the AI is told (`place`):
    one the page shows as it is for any objects (part "fixed": its path, parameters and
    definitions), or one its script wrote (part "result")."""

    part: str
    count: int
    place: str
    text: str

    @property
    def key(self) -> tuple[str, int, str]:
        """What a line is read by once: its words for its count, wherever they are."""
        return self.part, self.count, self.text


class Misread(NamedTuple):
    """A line read wrong: the words in it that point to the objects, and what does not fit."""

    word: str
    problem: str


def other_count(counts: Iterable[int]) -> int:
    """The first of LINE_COUNTS none of `counts` (the objects built for, and those of the model
    built on) is."""
    counts = set(counts)
    return next((count for count in LINE_COUNTS if count not in counts), max(LINE_COUNTS) + 1)


def fixed_lines(path: dict, params: Any, assumptions: list[str], counts: Iterable[int]) -> list[Line]:
    """What the page shows of a model as it is for any objects, read for other_count(counts): each
    step's label and what it does, each parameter's label and hint, and each definition; each text
    once."""
    count = other_count(counts)
    found: list[tuple[str, str]] = []
    for step in path["steps"]:
        no = spec.step_no(path, step["id"])
        found.append((wi.text("build.readback.step_label", no=no), step.get("label") or ""))
        found.append((wi.text("build.readback.step_does", no=no, label=step.get("label") or ""), step.get("does") or ""))
    for param in params if isinstance(params, list) else []:
        if spec.is_record(param) and isinstance(param.get("label"), str):
            found.append((wi.text("build.readback.param_label", name=param.get("name")), param["label"]))
        if spec.is_record(param) and isinstance(param.get("hint"), str):
            found.append((wi.text("build.readback.param_hint", name=param.get("name")), param["hint"]))
    found += [(wi.text("build.readback.assumption", no=no), text) for no, text in enumerate(assumptions, 1)]
    return _once([Line("fixed", count, place, text.strip()) for place, text in found])


def result_lines(result: dict, count: int, path: dict | None) -> list[Line]:
    """The words a script wrote of a run for `count` objects that may speak of them, read for that
    count: the summary, the headline's and figures' labels, the factors' label, and each step's note
    and calculation; each text once. Not what is listed of each item or factor: each is of one."""
    texts = [
        text
        for text in spec.result_texts(result)
        if text.field in ("summary", "headline", "figure", "note", "calc") or text.where == "factors.label"
    ]
    return _once([Line("result", count, field_name(text, path), text.text.strip()) for text in texts])


def _once(lines: list[Line]) -> list[Line]:
    seen: set[str] = set()
    kept = []
    for line in lines:
        if line.text and line.text not in seen:
            seen.add(line.text)
            kept.append(line)
    return kept


def chosen_runs(runs: list[tuple[list, dict]], counts: Iterable[int]) -> dict[int, tuple[list, dict]]:
    """The runs of a model for other objects (their codes and result, those to read first first)
    whose words are read, by how many objects each was for: the first whose count is none of
    `counts` (the objects built for, and those of the model built on); else, when those are two
    counts, the first for each count, for its words may be written for the other."""
    counts = set(counts)
    by_count: dict[int, tuple[list, dict]] = {}
    for codes, result in runs:
        by_count.setdefault(len(codes), (codes, result))
    outside = next((count for count in by_count if count not in counts), None)
    if outside is not None:
        return {outside: by_count[outside]}
    return by_count if len(counts) > 1 else {}


def _bare(text: str) -> str:
    return _SPACE.sub("", text).casefold()


async def read_lines(model_name: str, question: str, label: str, lines: list[Line]) -> tuple[Misread | None, ...] | None:
    """What a model reading `lines` back says of each, with its thinking off: None for one whose
    words pointing to the objects fit its count, else what does not (Misread). A reading must give
    each line its count, in order, or it is refused; a verdict whose words are not in its line is
    another line's, and dropped. None when no reading can be had (see read_back)."""
    parts: list[str] = []
    group: list[str] = []
    for no, line in enumerate(lines, 1):
        group.append(wi.text("build.readback.line", no=no, count=line.count, place=line.place, text=line.text))
        after = lines[no] if no < len(lines) else None
        if after is None or (after.part, after.count) != (line.part, line.count):
            joined = "\n".join(group)
            parts.append(
                wi.text("build.readback.fixed_part", lines=joined)
                if line.part == "fixed"
                else wi.text("build.readback.result_part", count=line.count, lines=joined)
            )
            group = []
    kept: dict[str, tuple[Misread | None, ...]] = {}

    async def hand_in(args: dict) -> str:
        readings = args.get("readings")
        if (
            not isinstance(readings, list)
            or len(readings) != len(lines)
            or not all(
                spec.is_record(reading)
                and isinstance(reading.get("reads_well"), bool)
                and spec.is_number(reading.get("count"))
                and reading["count"] == line.count
                for line, reading in zip(lines, readings)
            )
        ):
            raise Refused(wi.text("build.readback.lines_refused"))
        verdicts: list[Misread | None] = []
        for line, reading in zip(lines, readings):
            problem = reading.get("problem").strip() if isinstance(reading.get("problem"), str) else ""
            if reading["reads_well"]:
                verdicts.append(None)
                continue
            if not problem:
                raise Refused(wi.text("build.readback.lines_refused"))
            pointing = reading.get("pointing") if isinstance(reading.get("pointing"), str) else ""
            words = [pointing.strip(), *(piece.strip() for piece in pointing.split(POINTING_SEP))]
            word = next((word for word in words if word and _bare(word) in _bare(line.text)), None)
            verdicts.append(Misread(word, problem) if word else None)
        kept["lines"] = tuple(verdicts)
        return ""

    tool = _tool(
        hand_in,
        {
            "count": wi.text("build.readback.lines_count"),
            "pointing": wi.text("build.readback.lines_pointing"),
            "reads_well": wi.text("build.readback.lines_reads_well"),
            "problem": wi.text("build.readback.lines_problem"),
        },
    )
    try:
        await _reading(
            model_name,
            wi.text("build.readback.lines_system"),
            wi.text("build.readback.lines_user", question=question, label=label, parts="\n\n".join(parts)),
            tool,
            lambda: "lines" in kept,
        )
    except Exception as error:  # nothing is said of the lines: a reading is a check, not the build
        logger.warning("[BknAgent] what-if: the words of a model could not be read back for other counts: %r", error)
        return None
    if "lines" not in kept:
        logger.warning("[BknAgent] what-if: the words of a model were read back with no answer")
    return kept.get("lines")


def miscounted(lines: list[Line], verdicts: tuple[Misread | None, ...], codes: dict[int, str]) -> tuple[list[str], list[Line]]:
    """What goes back to the AI of the lines read wrong, with where each is and what does not fit:
    one text for those the page shows as they are, and one for those of each run of the script
    (`codes`, the objects it was run for by their count, joined), as many lines of each as
    PLACES_TOLD; with the lines told, so that those past it are read again. Plain texts, not
    problems: what a reader finds is never said with a model."""
    wrong = [(line, verdict) for line, verdict in zip(lines, verdicts) if verdict is not None]
    told: list[Line] = []

    def places(found: list[tuple[Line, Misread]]) -> str:
        told.extend(line for line, _ in found[:PLACES_TOLD])
        return "\n".join(
            wi.text("build.readback.place", place=line.place, text=spec.excerpt(line.text, verdict.word), problem=verdict.problem)
            for line, verdict in found[:PLACES_TOLD]
        )

    texts = []
    fixed = [(line, verdict) for line, verdict in wrong if line.part == "fixed"]
    if fixed:
        texts.append(wi.text("build.readback.fixed_told", count=fixed[0][0].count, places=places(fixed)))
    for count in dict.fromkeys(line.count for line, _ in wrong if line.part == "result"):
        found = [(line, verdict) for line, verdict in wrong if line.part == "result" and line.count == count]
        texts.append(wi.text("build.readback.result_told", codes=codes.get(count, ""), count=count, places=places(found)))
    return texts, told


def settle(
    generic: str | None,
    heard: Heard | None,
    check: Callable[[str], list[str]],
    asked: bool,
    params: Any,
    counts: Iterable[int] = (),
) -> tuple[str | None, list[str], str | None]:
    """The generic as kept once read back, what goes back to the AI, and what it is told of a
    correction taken. Read well, or not read, it is kept. Read wrong, the reader's correction is
    taken when it holds: another text, that `check` (spec.generic_problems) finds nothing in,
    writing the same value placeholders as often and, with its values put in, the same numbers
    but for a count of the objects (how many the model is built for and the model built on is,
    `counts`) it may drop ("these 2 products"). Else none is kept, and what reads wrong goes back
    (only when a generic is `asked` for, as spec.texts_problems has it), said as a generic not
    kept."""
    if generic is None or heard is None or (heard.reads_well and not heard.alone):
        return generic, [], None
    # A generic that is no question on its own is written anew by the AI, never corrected here.
    fixed = "" if heard.alone else (heard.generic or "").strip()
    if (
        fixed
        and fixed != generic
        and not check(fixed)
        and _same_numbers(spec.fill_values(fixed, params), spec.fill_values(generic, params), counts)
        and Counter(spec.slots_of(fixed, params)) == Counter(spec.slots_of(generic, params))
    ):
        return fixed, [], wi.text("build.readback.fixed", problem=heard.problem, generic=fixed)
    return None, [spec.Problem(told_of(heard), wi.text("spec.texts.generic_said"))] if asked else [], None


def told_of(heard: Heard) -> str:
    """What goes back to the AI of a generic read wrong (see settle): that it is no question on
    its own, or what does not read well with another number of objects put in."""
    if heard.alone:
        return wi.text("build.readback.alone_told", problem=heard.alone, examples=heard.shown)
    return wi.text("build.readback.told", problem=heard.problem, examples=heard.shown)


def _same_numbers(fixed: str, generic: str, counts: Iterable[int]) -> bool:
    """Whether a correction writes the numbers the generic does, none added or changed, and drops
    none but a count of the objects (`counts`): that is part of what names them."""
    written, were = spec.numbers_of(fixed), spec.numbers_of(generic)
    dropped = were - written
    return not written - were and set(dropped) <= {spec.slot_text(count) for count in counts}
