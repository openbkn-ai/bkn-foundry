# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The Eval assistant, the object metric designer and the graph explorer's two
Agents serve Professional features. Every edition seeds them; below
Professional the public surface neither lists nor runs them, and a licence
change applies without a restart."""

import asyncio

from app.models import AgentRow
from app.test.test_metric_design import URL as METRIC_URL
from app.test.test_metric_design import request as metric_request
from app.test.test_public_execution import AUTH, BODY, URL, environment, parse_sse

PAID = ("eval_assistant", "graph_explorer", "analysis_writer", "object_metric_designer")
# The paid Agents a client runs through POST /executions.
RUN_THROUGH_EXECUTIONS = ("eval_assistant", "graph_explorer", "analysis_writer")
ADMIN = "/api/bkn-agent/v1/admin/agents"


async def seed(factory):
    async with factory() as session:
        for agent_id in PAID:
            session.add(
                AgentRow(
                    f_agent_id=agent_id, f_name=agent_id, f_mode="chat",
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


async def hidden(client):
    """Every public route answers as if the Agent were not there."""
    assert await listed(client) == ["studio_smart_qa"]
    for agent_id in RUN_THROUGH_EXECUTIONS:
        run = {**BODY, "agent_id": agent_id, "client_request_id": f"run-{agent_id}"}
        response = await client.post(URL, json=run, headers=AUTH)
        assert response.status_code == 404, (agent_id, response.text)
    metric_run = metric_request().model_dump(mode="json")
    assert (await client.post(METRIC_URL, json=metric_run, headers=AUTH)).status_code == 404
    for agent_id in PAID:
        for path in ("", "/prompt", "/versions"):
            response = await client.get(f"{ADMIN}/{agent_id}{path}", headers=AUTH)
            assert response.status_code == 404, (agent_id, path, response.text)
        update = await client.put(
            f"{ADMIN}/{agent_id}", json={"limits": {"max_turns": 3}}, headers=AUTH
        )
        assert update.status_code == 404, update.text
    for agent_id in RUN_THROUGH_EXECUTIONS:
        me = f"/api/bkn-agent/v1/me/agents/{agent_id}"
        setting = await client.get(f"{me}/setting", headers=AUTH)
        assert setting.status_code == 404, (agent_id, setting.text)
        config = await client.get(f"{me}/config?kn_id=network-1", headers=AUTH)
        assert config.status_code == 404, (agent_id, config.text)


def test_community_neither_lists_nor_runs_professional_builtins(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            await seed(factory)
            await hidden(client)
            assert not calls

    asyncio.run(run())


def test_professional_serves_them_and_a_lapsed_licence_hides_them_again(
    monkeypatch, professional_edition
):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            await seed(factory)
            assert await listed(client) == ["studio_smart_qa", *PAID]
            for agent_id in PAID:
                detail = await client.get(f"{ADMIN}/{agent_id}", headers=AUTH)
                assert detail.status_code == 200, detail.text
            for agent_id in RUN_THROUGH_EXECUTIONS:
                run = {**BODY, "agent_id": agent_id, "client_request_id": f"run-{agent_id}"}
                response = await client.post(URL, json=run, headers=AUTH)
                assert response.status_code == 200, (agent_id, response.text)
                assert parse_sse(response.text)[-1][1]["status"] == "succeeded"
            assert [call.agent_id for call in calls] == list(RUN_THROUGH_EXECUTIONS)

            professional_edition(False)
            calls.clear()
            await hidden(client)
            assert not calls

    asyncio.run(run())
