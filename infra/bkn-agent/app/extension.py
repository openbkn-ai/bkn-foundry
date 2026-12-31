# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Socket for the paid editions.

The Community runtime mounts three kinds of tools: ``context_loader``,
``builtin`` and ``agent``. A ``toolbox`` reference, an external ``mcp``
reference and Skill mounts (``skills`` / ``skill_ids``, with the
``read_skill_file`` tool that reads them) are Professional capabilities. So are
the built-in Agents behind Professional and Enterprise features (the graph
explorer, what-if, metric design, Eval and business provenance Agents): the core
only reserves their ids (``app.public_auth``). Their implementation is not in
this repository: it ships as a separate Python distribution in the enterprise
repository, and the Community image does not install it.

How an enterprise distribution plugs in is the bkn-foundry#277 design: it
declares an entry point in the ``openbkn.ee`` group, and ``load()`` below (run
once at startup) calls it with a :class:`Registry`. The callable installs one
:class:`ProfessionalMounts` and adds what its Agents need: routes
(``add_router``), built-in tool providers (``add_builtin_provider``),
structured executions (``add_structured_execution``) and the text of its errors
(``add_error_messages``). Nothing here imports the enterprise package by name.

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
distribution that cannot say serves none of them. The routes a distribution adds
stay registered under a lapsed licence: they check the edition they need, or
answer through the Agents they run, which are then not served.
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
    # The licence's tier while ``licensed`` holds (professional, enterprise or industry), asked
    # like it on every use. With a default, so a distribution built before it still registers;
    # without it no Enterprise feature is served.
    edition: Optional[Callable[[], str]] = None


@dataclass(frozen=True)
class StructuredExecution:
    """An entry that runs one built-in Agent through the public execution path
    and ends in one validated object, such as the metric designer's proposal.

    The run designs something for a network: it needs a user account, never an
    execution credential, with write access to the network's settings unless
    ``authorize`` says what the run needs instead; its Agent mounts no tools or
    Skills. The model answers in ``schema(request)``
    with ``instructions(request)`` appended to its system prompt; the answer is
    checked with ``validate`` and, when that raises ``error``, mended once with
    ``repair``. The checked object is kept on the run's result under
    ``result_key`` and sent as an event of that name before the result.

    The request is a pydantic model with ``model_id`` (the model chosen, or
    None) and ``scope`` (what it designs for; a thread keeps one scope). The run
    keeps it under ``request_key``.
    """

    protocol: str
    agent_id: str
    request_key: str
    result_key: str
    # The model error code that means its output did not match the schema.
    invalid_code: str
    # What validate and repair raise when the output cannot be used.
    error: type[Exception]
    schema: Callable[[Any], dict]
    instructions: Callable[[Any], str]
    # (content, request) -> the checked object.
    validate: Callable[[Any, Any], dict]
    # (model, content, request, error) -> the mended object.
    repair: Callable[[Any, Any, Any, Exception], Awaitable[dict]]
    # error -> the failure the run keeps.
    failure: Callable[[Exception], str]
    # The error for an answer that did not match the schema at all.
    schema_error: Callable[[], Exception]
    # The checked object -> the run's answer text.
    summary: Callable[[dict], str]
    # (account, kn_id, request) -> raises an HTTP error unless the account may run the request,
    # given as its JSON form (what the run keeps under ``request_key``). Asked when a run starts
    # and whenever its account reads or cancels it. None: write access to the network's settings.
    authorize: Optional[Callable[[Any, str, dict], Awaitable[None]]] = None


PROJECT_CHAT_AGENT_ID = "bkn-project-assistant"
ASSISTANT_AGENT_ID = "global_assistant"
# What the assistant sends out when no other Agent fits the goal.
ASSISTANT_WORKER_AGENT_ID = "assistant_worker"
APP_BUILDER_AGENT_ID = "workshop_app_builder"
# Answers questions about a Workshop page, in its chat and for its custom components.
PAGE_AGENT_ID = "workshop_page_agent"
# Agents that run only through their own entry point, which checks what the
# general chat, task and thread routes do not know about: they answer as missing there.
OWN_ENTRY_AGENT_IDS = frozenset(
    {PROJECT_CHAT_AGENT_ID, ASSISTANT_AGENT_ID, APP_BUILDER_AGENT_ID, PAGE_AGENT_ID}
)


@dataclass(frozen=True)
class ProjectChatExecution:
    """A built-in Chat Agent whose tools operate within one project."""

    agent_id: str
    provider_name: str
    authorize: Callable[[Any, str], Awaitable[None]]
    turn_context_model: type


class Registry:
    """The object handed to an ``openbkn.ee`` entry point."""

    def set_professional_mounts(self, mounts: ProfessionalMounts) -> None:
        global _mounts
        _mounts = mounts

    def add_router(self, router: Any, *, tags: list[str]) -> None:
        """Routes served under the public API prefix, from startup on."""
        _routers.append((router, tuple(tags)))

    def add_builtin_provider(self, provider: Any) -> None:
        """A built-in tool provider (``app.core.builtin_tools.Provider``)."""
        from app.core import builtin_tools

        builtin_tools.register(provider)
        _providers.append(provider.name)

    def add_structured_execution(self, execution: StructuredExecution) -> None:
        if execution.protocol in _structured or any(
            item.agent_id == execution.agent_id for item in _structured.values()
        ):
            raise ValueError(f"structured execution {execution.protocol} is already registered")
        _structured[execution.protocol] = execution

    def add_project_chat_execution(self, execution: ProjectChatExecution) -> None:
        if execution.agent_id != PROJECT_CHAT_AGENT_ID or execution.agent_id in _project_chats:
            raise ValueError(f"unsupported or duplicate project Chat Agent {execution.agent_id}")
        _project_chats[execution.agent_id] = execution

    def add_task_adapter(self, adapter: Any) -> None:
        """A kind of work the assistant can start (``app.assistant.registry.TaskAdapter``)."""
        from app.assistant import registry

        registry.add_task_adapter(adapter, paid=True)

    def add_notification_kinds(self, kinds: list[Any]) -> None:
        """bkn-notify kinds that say how such work ended (``registry.NotificationKind``)."""
        from app.assistant import registry

        registry.add_notification_kinds(kinds, paid=True)

    def add_subagent(self, spec: Any, *, name: str | None = None) -> None:
        """An Agent the assistant can send out (``app.assistant.registry.SubAgentSpec``)."""
        from app.assistant import registry

        registry.add_subagent(spec, name=name, paid=True)

    def add_condition(self, condition: Any) -> None:
        """Something a schedule can watch (``app.assistant.registry.Condition``)."""
        from app.assistant import registry

        registry.add_condition(condition, paid=True)

    def add_api_catalog(self, name: str, catalog: Any) -> None:
        """Platform APIs the assistant can call (``app.assistant.apis.Catalog``)."""
        from app.assistant import registry

        registry.add_api_catalog(name, catalog, paid=True)

    def add_error_messages(
        self, *, en_us: dict[str, dict], zh_cn: dict[str, dict]
    ) -> None:
        """Error envelopes for the enterprise code's own message keys."""
        from app.commons.i18n import en_us as en_catalog
        from app.commons.i18n import zh_cn as zh_catalog

        en_catalog.error_messages.update(en_us)
        zh_catalog.error_messages.update(zh_cn)


_mounts: Optional[ProfessionalMounts] = None
_routers: list[tuple[Any, tuple[str, ...]]] = []
_providers: list[str] = []
_structured: dict[str, StructuredExecution] = {}
_project_chats: dict[str, ProjectChatExecution] = {}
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
    """Forget every registration (a failed load, or a test). Routes already
    added to an app stay there; they answer through Agents no longer served."""
    from app.assistant import registry
    from app.core import builtin_tools

    global _mounts, _loaded
    _mounts = None
    _routers.clear()
    for name in _providers:
        builtin_tools.unregister(name)
    _providers.clear()
    _structured.clear()
    _project_chats.clear()
    registry.reset_paid()
    _loaded = False


def routers() -> list[tuple[Any, tuple[str, ...]]]:
    """The routes the distribution added, with their tags."""
    return list(_routers)


def structured_execution(protocol: str) -> Optional[StructuredExecution]:
    return _structured.get(protocol)


def structured_execution_for(agent_id: str) -> Optional[StructuredExecution]:
    return next((item for item in _structured.values() if item.agent_id == agent_id), None)


def project_chat_execution(agent_id: str) -> Optional[ProjectChatExecution]:
    return _project_chats.get(agent_id)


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
