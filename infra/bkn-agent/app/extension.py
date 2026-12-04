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
features are served (``app.public_auth.builtin_served``).
"""

from __future__ import annotations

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
