# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The Agents every edition can send out; importing the module registers them."""

from app.assistant.i18n import tr
from app.assistant.registry import SubAgentSpec, Text, add_subagent

add_subagent(
    SubAgentSpec(
        agent_id="studio_smart_qa",
        summary=Text(*tr("Answers a question from the data of one knowledge network; read-only")),
        edition="community",
    )
)
