# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Socket for the Professional-edition tool mounts.

The Community runtime mounts three kinds of tools: ``context_loader``,
``builtin`` and ``agent``. A ``toolbox`` reference, an external ``mcp``
reference and Skill mounts (``skills`` / ``skill_ids``, with the
``read_skill_file`` tool that reads them) are Professional capabilities. Their
implementation is not in this repository: it ships as a separate Python
distribution in the enterprise repository, and the Community image does not
install it.

How an enterprise distribution plugs in is the bkn-foundry#277 design: it
declares an entry point in the ``openbkn.ee`` group, and ``load()`` below (run
once at startup) calls it with a :class:`Registry`. The callable installs one
:class:`ProfessionalMounts`. Nothing here imports the enterprise package by name.

Without the distribution, or while its licence check says the deployment is
below Professional:

* saving an agent with a paid mount is refused (403, ``BknAgent.ToolRef.EditionRequired``
  / ``BknAgent.Skill.EditionRequired``);
* an agent that already carries such a mount still runs, with the paid mount
  skipped and the reason logged, so a Professional agent that falls back to
  Community degrades instead of becoming unusable.

The same answer decides whether the built-in Agents behind Professional
features are served (``app.public_auth.builtin_served``). Enterprise features
(the what-ifs) also ask which tier the licence is (``enterprise``); a
distribution that cannot say serves none of them.

The what-if stages read the Skills a network carries for a question through the
same socket (``network_skills``); without them they run as before.
"""

from __future__ import annotations

import asyncio
import logging
from dataclasses import dataclass
from importlib import metadata
from typing import Any, Awaitable, Callable, Optional

from app.errors import forbidden

logger = logging.getLogger("bkn-agent.extension")

ENTRY_POINT_GROUP = "openbkn.ee"

# ToolRef types that need the Professional distribution.
PAID_TOOL_TYPES = frozenset({"toolbox", "mcp"})

ToolsLoader = Callable[[list[dict], str, str], Awaitable[list[Any]]]
SkillsLoader = Callable[[list[str], str, str], Awaitable[str]]
SkillReader = Callable[[str, str], Any]
# (kn_id, query, account_id, account_type) -> the network's Skills for the query: [{id, name, content}].
NetworkSkillsLoader = Callable[[str, str, str, str], Awaitable[list[dict]]]
# How long the what-if stages wait for a network's Skills before going on without them.
NETWORK_SKILLS_TIMEOUT_S = 15
# Licence tiers that hold the Enterprise features, as the distribution's `edition` names them.
ENTERPRISE_OR_ABOVE = frozenset({"enterprise", "industry"})


@dataclass(frozen=True)
class ProfessionalMounts:
    """What the enterprise distribution provides.

    ``licensed`` is asked on every use, never cached by the caller: a licence
    that expires or arrives late has to take effect without a restart.
    """

    licensed: Callable[[], bool]
    # type=toolbox refs of the run -> LangChain tools (a failure is an error).
    load_toolbox_tools: ToolsLoader
    # type=mcp refs of the run -> LangChain tools.
    load_mcp_tools: ToolsLoader
    # Skill ids -> the text appended to the system prompt.
    load_skills: SkillsLoader
    # (account_id, account_type) -> the read_skill_file tool.
    skill_reader_tool: SkillReader
    # The Skills of a network that bear on a question, for the what-if stages to keep to. With a
    # default, so a distribution built before it still registers.
    load_network_skills: Optional[NetworkSkillsLoader] = None
    # The licence's tier while ``licensed`` holds (professional, enterprise or industry), asked
    # like it on every use. With a default, so a distribution built before it still registers;
    # without it no Enterprise feature is served.
    edition: Optional[Callable[[], str]] = None


class Registry:
    """The object handed to an ``openbkn.ee`` entry point."""

    def set_professional_mounts(self, mounts: ProfessionalMounts) -> None:
        global _mounts
        _mounts = mounts

    def add_error_messages(
        self, *, en_us: dict[str, dict], zh_cn: dict[str, dict]
    ) -> None:
        """Error envelopes for the enterprise code's own message keys."""
        from app.commons.i18n import en_us as en_catalog
        from app.commons.i18n import zh_cn as zh_catalog

        en_catalog.error_messages.update(en_us)
        zh_catalog.error_messages.update(zh_cn)


_mounts: Optional[ProfessionalMounts] = None
_loaded = False


def load() -> None:
    """Discover and run the ``openbkn.ee`` entry points, once per process.

    A broken enterprise distribution must not take Community capability down
    with it: a failing entry point is logged and the process runs as Community.
    """
    global _loaded
    if _loaded:
        return
    _loaded = True
    for entry_point in metadata.entry_points(group=ENTRY_POINT_GROUP):
        try:
            entry_point.load()(Registry())
        except Exception:
            logger.exception(
                "[Extension] enterprise entry point %s failed; running as Community",
                entry_point.name,
            )
            reset()
            return
    if _mounts is not None:
        logger.info("[Extension] Professional mounts registered")


def reset() -> None:
    """Forget every registration (a failed load, or a test)."""
    global _mounts, _loaded
    _mounts = None
    _loaded = False


def mounts() -> Optional[ProfessionalMounts]:
    """The Professional mounts in force now, or None when they are unavailable."""
    if _mounts is None:
        return None
    try:
        return _mounts if _mounts.licensed() else None
    except Exception:
        logger.exception("[Extension] licence check failed; treating as Community")
        return None


def professional() -> bool:
    """Whether this deployment runs at Professional or above right now."""
    return mounts() is not None


def enterprise() -> bool:
    """Whether this deployment runs at Enterprise or above right now. A
    distribution that does not say its licence's tier answers no."""
    paid = mounts()
    if paid is None or paid.edition is None:
        return False
    try:
        return paid.edition() in ENTERPRISE_OR_ABOVE
    except Exception:
        logger.exception("[Extension] edition check failed; treating as below Enterprise")
        return False


def paid_ref_types(tool_refs: list) -> list[str]:
    """The distinct paid ref types an agent's tools carry, in order of appearance."""
    found: list[str] = []
    for ref in tool_refs or []:
        kind = ref.get("type") if isinstance(ref, dict) else None
        if kind in PAID_TOOL_TYPES and kind not in found:
            found.append(kind)
    return found


def require_edition_for_save(tool_refs: list, skills: list) -> None:
    """Refuse to save an agent that mounts something this edition cannot run."""
    if mounts() is not None:
        return
    kinds = paid_ref_types(tool_refs)
    if kinds:
        raise forbidden("BknAgent.ToolRef.EditionRequired", ref_type=", ".join(kinds))
    if skills:
        raise forbidden("BknAgent.Skill.EditionRequired")


async def load_skills(skill_ids: list[str], account_id: str, account_type: str) -> str:
    """The system-prompt text for the agent's Skill mounts.

    Empty when there are none, and also, with a logged reason, when this edition
    cannot load Skills: the run goes on without them.
    """
    if not skill_ids:
        return ""
    paid = mounts()
    if paid is None:
        logger.warning(
            "[Skills] skipped %d Skill mount(s): they need the Professional edition, "
            "which is not available in this deployment",
            len(skill_ids),
        )
        return ""
    return await paid.load_skills(skill_ids, account_id, account_type)


async def network_skills(kn_id: str, query: str, account_id: str, account_type: str) -> list[dict]:
    """The Skills of the network that bear on `query`, as [{id, name, content}].

    Empty, with the reason logged, when this edition cannot read them (no
    Professional distribution, a licence below it, or a distribution without the
    loader), when the network has none, and when reading them fails or takes
    longer than NETWORK_SKILLS_TIMEOUT_S: the caller goes on without them.
    """
    paid = mounts()
    if paid is None or paid.load_network_skills is None:
        logger.info("[Skills] network %s: its Skills are not read in this deployment", kn_id)
        return []
    try:
        found = await asyncio.wait_for(
            paid.load_network_skills(kn_id, query, account_id, account_type), NETWORK_SKILLS_TIMEOUT_S
        )
    except Exception:
        logger.warning("[Skills] network %s: reading its Skills failed; going on without them", kn_id, exc_info=True)
        return []
    skills = [
        {"id": item["id"], "name": item["name"], "content": item["content"]}
        for item in (found if isinstance(found, list) else [])
        if isinstance(item, dict)
        and all(isinstance(item.get(field), str) and item[field].strip() for field in ("id", "name", "content"))
    ]
    if not skills:
        logger.info("[Skills] network %s: no Skill bears on the question", kn_id)
    return skills
