"""Community edition: toolbox / mcp tool refs and Skill mounts are Professional.

Saving is refused with an edition error; an agent that already carries such a
mount still runs with the paid mount skipped. The Professional distribution is
simulated through the same extension socket an `openbkn.ee` entry point uses.
"""

import asyncio
import logging
from importlib import metadata

import pytest
from fastapi import HTTPException
from langchain_core.tools import StructuredTool

from app import extension
from app.core import tools as tools_module
from app.core.tools import _derive_agent_tool_name, load_tools
from app.models import AgentSpec


@pytest.fixture(autouse=True)
def _community():
    extension.reset()
    yield
    extension.reset()


def _install(licensed=lambda: True):
    calls = []

    def tool(name):
        async def run(x: str = "") -> str:
            return name

        return StructuredTool.from_function(coroutine=run, name=name, description=name)

    async def toolbox(refs, account_id, account_type):
        calls.append(("toolbox", [r["box_id"] for r in refs]))
        return [tool("box_tool")]

    async def mcp(refs, account_id, account_type):
        calls.append(("mcp", [r["url"] for r in refs]))
        return [tool("mcp_tool")]

    async def skills(ids, account_id, account_type):
        calls.append(("skills", list(ids)))
        return "\n# Skills\n"

    extension.Registry().set_professional_mounts(
        extension.ProfessionalMounts(
            licensed=licensed,
            load_toolbox_tools=toolbox,
            load_mcp_tools=mcp,
            load_skills=skills,
            skill_reader_tool=lambda a, t: tool("read_skill_file"),
        )
    )
    return calls


def test_community_image_has_no_enterprise_entry_point():
    assert list(metadata.entry_points(group=extension.ENTRY_POINT_GROUP)) == []
    extension.load()
    assert extension.mounts() is None


@pytest.mark.parametrize(
    "tools, skills, code",
    [
        ([{"type": "toolbox", "box_id": "b"}], [], "BknAgent.Edition.ToolRefRequired"),
        ([{"type": "mcp", "url": "http://x/mcp"}], [], "BknAgent.Edition.ToolRefRequired"),
        ([], ["skill-1"], "BknAgent.Edition.SkillRequired"),
    ],
)
def test_community_refuses_to_save_paid_mounts(tools, skills, code):
    spec = AgentSpec(name="a", tools=tools, skills=skills)
    with pytest.raises(HTTPException) as caught:
        extension.require_edition_for_save(spec.tools, spec.skills)
    assert caught.value.status_code == 403
    assert caught.value.detail["code"] == code


def test_community_saves_the_free_mounts():
    spec = AgentSpec(
        name="a",
        tools=[
            {"type": "context_loader"},
            {"type": "agent", "agent_id": "x"},
        ],
    )
    extension.require_edition_for_save(spec.tools, spec.skills)


def test_professional_saves_paid_mounts_only_while_licensed():
    state = {"on": True}
    _install(licensed=lambda: state["on"])
    spec = AgentSpec(name="a", tools=[{"type": "toolbox", "box_id": "b"}], skills=["s"])
    extension.require_edition_for_save(spec.tools, spec.skills)
    state["on"] = False
    with pytest.raises(HTTPException):
        extension.require_edition_for_save(spec.tools, spec.skills)


def test_create_route_refuses_before_touching_the_database():
    from app.auth import Account
    from app.routers import agents

    spec = AgentSpec(name="paid", tools=[{"type": "toolbox", "box_id": "b"}])
    with pytest.raises(HTTPException) as caught:
        asyncio.run(agents.create_agent(spec, Account(account_id="u", account_type="user"), None))
    assert caught.value.status_code == 403
    assert caught.value.detail["code"] == "BknAgent.Edition.ToolRefRequired"


def test_import_reports_a_paid_agent_as_failed_and_goes_on(monkeypatch):
    from types import SimpleNamespace

    from app.auth import Account
    from app.models import AgentExportItem, ExportPackage, ImportRequest
    from app.routers import impex

    written = []

    async def no_conflict(*_a, **_k):
        return None

    async def upsert(session, agent_id, spec, account_id, commit=True):
        written.append(agent_id)
        return SimpleNamespace(agent_id=agent_id, name=spec.name), "created"

    class _Session:
        async def commit(self):
            pass

    monkeypatch.setattr(impex.dao, "check_import_conflict", no_conflict)
    monkeypatch.setattr(impex.dao, "upsert_agent_with_id", upsert)

    package = ExportPackage(
        exported_at=1,
        items=[
            AgentExportItem(agent_id="p1", spec=AgentSpec(name="paid", skills=["s"])),
            AgentExportItem(
                agent_id="p2",
                spec=AgentSpec(name="paid_tb", tools=[{"type": "toolbox", "box_id": "b"}]),
            ),
            AgentExportItem(agent_id="f1", spec=AgentSpec(name="free", tools=[{"type": "context_loader"}])),
        ],
    )
    result = asyncio.run(
        impex.import_agents(
            ImportRequest(package=package), Account(account_id="u", account_type="user"), _Session()
        )
    )
    # The paid items fail one by one and the free item after them is still imported.
    assert [(r.agent_id, r.action) for r in result.results] == [
        ("p1", "failed"),
        ("p2", "failed"),
        ("f1", "created"),
    ]
    assert written == ["f1"]
    assert all("Professional" in r.error or "专业版" in r.error for r in result.results[:2])


def test_existing_agent_with_paid_refs_runs_with_them_skipped(caplog):
    from pydantic import BaseModel

    from app.core import builtin_tools

    class _Ctx(BaseModel):
        pass

    async def noop(note: str = "") -> str:
        return "ok"

    provider = builtin_tools.Provider(
        name="test_edition_provider",
        tool_names=frozenset({"free_tool"}),
        context_key="edition",
        context_model=_Ctx,
        factory=lambda run: [StructuredTool.from_function(coroutine=noop, name="free_tool", description="d")],
        result_key="edition_result",
        result=lambda run: {},
    )
    builtin_tools.register(provider)
    builtin_tools.set_current(
        builtin_tools.Run(provider=provider, kn_id="kn", context=_Ctx(), account_id="u", account_type="user")
    )
    refs = [
        {"type": "toolbox", "box_id": "b"},
        {"type": "mcp", "url": "http://x/mcp"},
        {"type": "builtin", "provider": "test_edition_provider"},
    ]
    try:
        with caplog.at_level(logging.WARNING, logger="bkn-agent.tools"):
            loaded = asyncio.run(load_tools(refs, "u", "user", skill_ids=["s"]))
    finally:
        builtin_tools._providers.pop(provider.name, None)
        builtin_tools.set_current(None)
    # Only the paid refs are skipped: the free builtin tool still mounts, and
    # no Skill reader is added in Community.
    assert [t.name for t in loaded] == ["free_tool"]
    assert "skipped 1 toolbox and 1 mcp" in caplog.text


def test_skills_are_skipped_with_a_reason_in_community(caplog):
    with caplog.at_level(logging.WARNING, logger="bkn-agent.extension"):
        text = asyncio.run(extension.load_skills(["s1", "s2"], "u", "user"))
    assert text == ""
    assert "Professional edition" in caplog.text
    assert asyncio.run(extension.load_skills([], "u", "user")) == ""


def test_professional_loads_paid_mounts_and_the_skill_reader():
    calls = _install()
    refs = [{"type": "toolbox", "box_id": "b"}, {"type": "mcp", "url": "http://x/mcp"}]
    loaded = asyncio.run(load_tools(refs, "u", "user", skill_ids=["s"]))
    assert [t.name for t in loaded] == ["box_tool", "mcp_tool", "read_skill_file"]
    assert calls == [("toolbox", ["b"]), ("mcp", ["http://x/mcp"])]
    assert asyncio.run(extension.load_skills(["s"], "u", "user")) == "\n# Skills\n"


def test_professional_skill_reader_never_mounts_alone():
    _install()
    assert asyncio.run(load_tools([], "u", "user", skill_ids=[])) == []
    only_skills = asyncio.run(load_tools([], "u", "user", skill_ids=["s"]))
    assert [t.name for t in only_skills] == ["read_skill_file"]


def _with_network_skills(loader, licensed=lambda: True):
    async def unused(*args):
        raise AssertionError("no paid mount is loaded here")

    extension.Registry().set_professional_mounts(
        extension.ProfessionalMounts(
            licensed=licensed,
            load_toolbox_tools=unused,
            load_mcp_tools=unused,
            load_skills=unused,
            skill_reader_tool=lambda a, t: None,
            load_network_skills=loader,
        )
    )


def test_a_networks_skills_are_read_only_where_the_edition_reads_them(caplog):
    with caplog.at_level(logging.INFO, logger="bkn-agent.extension"):
        assert asyncio.run(extension.network_skills("kn-1", "取消订单", "u", "user")) == []
    assert "not read in this deployment" in caplog.text
    # A distribution built before the loader still registers, and reads none.
    _install()
    assert extension.mounts().load_network_skills is None
    assert asyncio.run(extension.network_skills("kn-1", "取消订单", "u", "user")) == []
    # Below Professional, the loader is not asked.
    asked = []

    async def loader(*args):
        asked.append(args)
        return [{"id": "s1", "name": "口径", "content": "只算未关闭的行"}]

    _with_network_skills(loader, licensed=lambda: False)
    assert asyncio.run(extension.network_skills("kn-1", "取消订单", "u", "user")) == []
    assert asked == []


def test_a_networks_skills_are_read_with_the_question_and_what_is_not_one_is_left_out():
    asked = []

    async def loader(kn_id, query, account_id, account_type):
        asked.append((kn_id, query, account_id, account_type))
        return [
            {"id": "s1", "name": "口径", "content": "只算未关闭的行", "score": 0.9},
            {"id": "s2", "name": "空的", "content": " "},
            "s3",
        ]

    _with_network_skills(loader)
    found = asyncio.run(extension.network_skills("kn-1", "取消订单", "u", "user"))
    assert found == [{"id": "s1", "name": "口径", "content": "只算未关闭的行"}]
    assert asked == [("kn-1", "取消订单", "u", "user")]


def test_a_reader_of_a_networks_skills_that_fails_reads_none(caplog):
    async def loader(*args):
        raise TimeoutError("context loader did not answer")

    _with_network_skills(loader)
    with caplog.at_level(logging.WARNING, logger="bkn-agent.extension"):
        assert asyncio.run(extension.network_skills("kn-1", "取消订单", "u", "user")) == []
    assert "reading its Skills failed" in caplog.text


def test_a_reader_of_a_networks_skills_that_does_not_answer_reads_none(monkeypatch, caplog):
    async def loader(*args):
        await asyncio.Event().wait()

    _with_network_skills(loader)
    monkeypatch.setattr(extension, "NETWORK_SKILLS_TIMEOUT_S", 0.01, raising=False)

    async def read():
        # Bounded here as well, so a reader the socket does not bound fails the test instead of hanging it.
        return await asyncio.wait_for(extension.network_skills("kn-1", "取消订单", "u", "user"), 2)

    with caplog.at_level(logging.WARNING, logger="bkn-agent.extension"):
        assert asyncio.run(read()) == []
    assert "reading its Skills failed" in caplog.text


def test_unknown_type_is_still_rejected():
    with pytest.raises(HTTPException) as caught:
        asyncio.run(load_tools([{"type": "xxx"}], "u", "user"))
    assert caught.value.status_code == 400


def test_a_failing_entry_point_leaves_community_running(monkeypatch, caplog):
    class _Boom:
        name = "boom"

        def load(self):
            def register(registry):
                raise RuntimeError("broken package")

            return register

    monkeypatch.setattr(extension.metadata, "entry_points", lambda group: [_Boom()])
    with caplog.at_level(logging.ERROR, logger="bkn-agent.extension"):
        extension.load()
    assert extension.mounts() is None
    assert "running as Community" in caplog.text


_OPENAI_NAME_RE = __import__("re").compile(r"^[a-zA-Z0-9_-]{1,64}$")


def test_agent_as_tool_name_is_openai_legal():
    name = _derive_agent_tool_name({}, "语义理解", "abcdef123456")
    assert _OPENAI_NAME_RE.match(name), name
    assert "语" not in name
    assert len(_derive_agent_tool_name({}, "a" * 200, "x")) == 64
    assert _derive_agent_tool_name({}, "translator", "x") == "agent_translator"
    assert (
        _derive_agent_tool_name({"name": "我的工具"}, "translator", "abcdef1234")
        == "tool_abcdef12"
    )
    assert _derive_agent_tool_name({"name": "my_tool"}, "translator", "x") == "my_tool"
    assert _OPENAI_NAME_RE.match(
        _derive_agent_tool_name({"name": "工具" * 40}, "x", "abcdef1234")
    )


def test_community_never_ships_the_paid_implementation():
    import importlib.util

    for module in ("app.core.toolbox", "app.core.skills", "openbkn_ee_bkn_agent"):
        assert importlib.util.find_spec(module) is None, module
    assert not hasattr(tools_module, "load_toolbox_tools")


def _edition(edition, licensed=lambda: True):
    async def unused(*args):
        raise AssertionError("no paid mount is loaded here")

    extension.Registry().set_professional_mounts(
        extension.ProfessionalMounts(
            licensed=licensed,
            load_toolbox_tools=unused,
            load_mcp_tools=unused,
            load_skills=unused,
            skill_reader_tool=lambda account_id, account_type: None,
            edition=edition,
        )
    )


def _broken():
    raise RuntimeError("hub answered nonsense")


@pytest.mark.parametrize(
    "edition, licensed, expected",
    [
        (lambda: "enterprise", lambda: True, True),
        (lambda: "industry", lambda: True, True),
        (lambda: "professional", lambda: True, False),
        (lambda: "enterprise", lambda: False, False),
        (None, lambda: True, False),
        (_broken, lambda: True, False),
    ],
)
def test_enterprise_needs_a_licence_whose_tier_is_enterprise_or_above(edition, licensed, expected):
    assert not extension.enterprise()
    _edition(edition, licensed)
    assert extension.enterprise() is expected
