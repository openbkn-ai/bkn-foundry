# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Built-in Agents behind paid features are served from their edition only:
Eval, object metric design, the graph explorer and BKN projects from
Professional, business provenance from Enterprise. Every edition keeps their
rows; below its edition every route, public or internal, answers as if the
Agent were not there, and a licence change applies without a restart."""

import asyncio

import pytest
from fastapi import HTTPException

from app import db
from app.core import tools
from app.errors import bad_request
from app.models import AgentRow
from app.public_auth import (
    BUILTIN_AGENT_IDS,
    COMMUNITY_AGENT_IDS,
    ENTERPRISE_AGENT_IDS,
    PROFESSIONAL_AGENT_IDS,
)
from app.test.test_public_execution import AUTH, BODY, URL, environment, parse_sse

# In System Admin display order, which follows BUILTIN_AGENT_IDS.
PAID = (
    "eval_assistant",
    "graph_explorer",
    "analysis_writer",
    "object_metric_designer",
    "business_knowledge_assistant",
    "handling_inputs_assistant",
    "task_analysis_assistant",
    "business_provenance_claim_attribution",
    "business_provenance_optimizer",
    "bkn-project-requirements",
)
# The paid Agents served from Enterprise only.
ENTERPRISE_PAID = (
    "task_analysis_assistant",
    "business_provenance_claim_attribution",
    "business_provenance_optimizer",
)
# The paid Agents a client runs through POST /executions.
RUN_THROUGH_EXECUTIONS = (
    "eval_assistant", "graph_explorer", "analysis_writer", "task_analysis_assistant",
)
ADMIN = "/api/bkn-agent/v1/admin/agents"
INTERNAL = "/api/bkn-agent/v1"
# The seeded owner, so only the edition can refuse an internal call.
OWNER = {"x-account-id": "admin", "x-account-type": "user"}


def test_every_builtin_agent_belongs_to_one_edition():
    assert COMMUNITY_AGENT_IDS == {
        "studio_smart_qa",
        "cypher_generation",
        "catalog-semantic-understanding",
        "resource-semantic-understanding",
        "global_assistant",
        "assistant_worker",
    }
    assert COMMUNITY_AGENT_IDS | PROFESSIONAL_AGENT_IDS == set(BUILTIN_AGENT_IDS)
    assert not COMMUNITY_AGENT_IDS & PROFESSIONAL_AGENT_IDS
    assert set(PAID) <= PROFESSIONAL_AGENT_IDS
    assert ENTERPRISE_AGENT_IDS <= PROFESSIONAL_AGENT_IDS
    assert set(ENTERPRISE_PAID) <= ENTERPRISE_AGENT_IDS


async def seed(factory):
    async with factory() as session:
        for agent_id in PAID:
            session.add(
                AgentRow(
                    f_agent_id=agent_id, f_name=agent_id.replace("-", "_"), f_mode="chat",
                    f_prompt_id="qa-prompt", f_tools=[], f_skills=[],
                    f_status="published", f_create_user="admin",
                    f_update_user="admin", f_create_time=1, f_update_time=1,
                )
            )
        await session.commit()


async def listed(client):
    response = await client.get(ADMIN, headers=AUTH)
    assert response.status_code == 200, response.text
    return [item["agent_id"] for item in response.json()]


async def internally_listed(client):
    response = await client.get(f"{INTERNAL}/agents?size=100", headers=OWNER)
    assert response.status_code == 200, response.text
    body = response.json()
    assert body["total"] == len(body["items"])
    return {item["agent_id"] for item in body["items"]}


async def sub_agent_refusal(agent_id):
    """Why mounting the Agent as another Agent's tool is refused."""
    with pytest.raises(HTTPException) as refused:
        await tools._agent_tool(
            {"type": "agent", "agent_id": agent_id}, "admin", "user", 0, None
        )
    return refused.value.detail["description"]


def reason(message_key, **params):
    return bad_request(message_key, **params).detail["description"]


async def hidden(client, agents=PAID):
    """Every route answers as if the Agents were not there."""
    assert await listed(client) == ["studio_smart_qa", *(a for a in PAID if a not in agents)]
    assert not set(agents) & await internally_listed(client)
    for agent_id in (a for a in RUN_THROUGH_EXECUTIONS if a in agents):
        run = {**BODY, "agent_id": agent_id, "client_request_id": f"run-{agent_id}"}
        response = await client.post(URL, json=run, headers=AUTH)
        assert response.status_code == 404, (agent_id, response.text)
        me = f"/api/bkn-agent/v1/me/agents/{agent_id}"
        setting = await client.get(f"{me}/setting", headers=AUTH)
        assert setting.status_code == 404, (agent_id, setting.text)
        config = await client.get(f"{me}/config?kn_id=network-1", headers=AUTH)
        assert config.status_code == 404, (agent_id, config.text)
    for agent_id in agents:
        for path in ("", "/prompt", "/versions"):
            response = await client.get(f"{ADMIN}/{agent_id}{path}", headers=AUTH)
            assert response.status_code == 404, (agent_id, path, response.text)
        update = await client.put(
            f"{ADMIN}/{agent_id}", json={"limits": {"max_turns": 3}}, headers=AUTH
        )
        assert update.status_code == 404, update.text

        internal = [
            client.get(f"{INTERNAL}/agents/{agent_id}", headers=OWNER),
            client.get(f"{INTERNAL}/agents/{agent_id}/task-version", headers=OWNER),
            client.get(f"{INTERNAL}/agents/{agent_id}/prompt", headers=OWNER),
            client.delete(f"{INTERNAL}/agents/{agent_id}", headers=OWNER),
            client.post(f"{INTERNAL}/invoke/{agent_id}", json={"message": "hi"}, headers=OWNER),
            client.post(
                f"{INTERNAL}/run", json={"agent_id": agent_id, "message": "hi"}, headers=OWNER
            ),
            client.post(
                f"{INTERNAL}/chat", json={"agent_id": agent_id, "message": "hi"}, headers=OWNER
            ),
            client.post(f"{INTERNAL}/export", json={"agent_ids": [agent_id]}, headers=OWNER),
        ]
        for response in await asyncio.gather(*internal):
            assert response.status_code == 404, (agent_id, response.request.url, response.text)
            assert response.json()["code"] == "BknAgent.NotFound", response.text
        assert await sub_agent_refusal(agent_id) == reason(
            "BknAgent.ToolRef.AgentUnavailable", agent_id=agent_id
        )


def test_community_serves_none_of_the_professional_builtins(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            monkeypatch.setattr(db, "SessionLocal", factory)
            await seed(factory)
            await hidden(client)
            assert not calls

    asyncio.run(run())


def test_enterprise_serves_them_and_a_lapsed_licence_hides_them_again(
    monkeypatch, enterprise_edition
):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            monkeypatch.setattr(db, "SessionLocal", factory)
            await seed(factory)
            assert await listed(client) == ["studio_smart_qa", *PAID]
            assert set(PAID) <= await internally_listed(client)
            for agent_id in PAID:
                detail = await client.get(f"{ADMIN}/{agent_id}", headers=AUTH)
                assert detail.status_code == 200, detail.text
                internal = await client.get(f"{INTERNAL}/agents/{agent_id}", headers=OWNER)
                assert internal.status_code == 200, internal.text
                # Served: the refusal is about the Agent's mode, not the edition.
                assert await sub_agent_refusal(agent_id) == reason(
                    "BknAgent.ToolRef.AgentNotTask", agent_id=agent_id, mode="chat"
                )
            for agent_id in RUN_THROUGH_EXECUTIONS:
                run = {**BODY, "agent_id": agent_id, "client_request_id": f"run-{agent_id}"}
                response = await client.post(URL, json=run, headers=AUTH)
                assert response.status_code == 200, (agent_id, response.text)
                assert parse_sse(response.text)[-1][1]["status"] == "succeeded"
            assert [call.agent_id for call in calls] == list(RUN_THROUGH_EXECUTIONS)
            exported = await client.post(
                f"{INTERNAL}/export", json={"agent_ids": list(PAID)}, headers=OWNER
            )
            assert exported.status_code == 200, exported.text

            enterprise_edition["licensed"] = False
            calls.clear()
            await hidden(client)
            assert not calls
            # Nor can a package be imported over them.
            imported = await client.post(
                f"{INTERNAL}/import", json={"package": exported.json()}, headers=OWNER
            )
            assert imported.status_code == 200, imported.text
            results = imported.json()["results"]
            assert [r["agent_id"] for r in results] == list(PAID)
            assert {r["action"] for r in results} == {"failed"}

    asyncio.run(run())


def test_professional_serves_all_but_the_enterprise_builtins(monkeypatch, enterprise_edition):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            monkeypatch.setattr(db, "SessionLocal", factory)
            await seed(factory)
            enterprise_edition["edition"] = "professional"
            await hidden(client, ENTERPRISE_PAID)
            for agent_id in (a for a in PAID if a not in ENTERPRISE_PAID):
                detail = await client.get(f"{ADMIN}/{agent_id}", headers=AUTH)
                assert detail.status_code == 200, (agent_id, detail.text)
            # Back at Enterprise, without a restart.
            enterprise_edition["edition"] = "enterprise"
            assert await listed(client) == ["studio_smart_qa", *PAID]

    asyncio.run(run())


def test_an_agent_goes_back_to_the_default_model_with_null_as_with_an_empty_string(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, _calls):
            url = f"{ADMIN}/studio_smart_qa"
            for default in (None, ""):
                for model in ("some-model", default):
                    response = await client.put(url, json={"model": model}, headers=AUTH)
                    assert response.status_code == 200, response.text
                    assert response.json()["model"] == (model or None)

    asyncio.run(run())
