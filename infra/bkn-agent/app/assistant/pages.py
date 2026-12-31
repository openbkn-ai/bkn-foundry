# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The pages the assistant can take a user to, and what a page tells of itself.

The model names a page and its parameters; Studio builds the path from its own
route table, so no URL the model wrote is ever opened.
"""

import json
from dataclasses import dataclass, field
from typing import Any, Mapping
from urllib.parse import urlencode
from zoneinfo import ZoneInfo

from pydantic import BaseModel, Field, field_validator

from app import extension
from app.assistant.i18n.zh_cn import PAGES

# About 600 tokens.
_PAGE_CHARS = 2400


class Selected(BaseModel):
    type: str = Field(max_length=50)
    id: str = Field(max_length=200)


class PageAction(BaseModel):
    """Something the page on screen can do that changes only what it shows."""

    id: str = Field(max_length=64)
    description: str = Field(default="", max_length=200)
    params: dict[str, Any] = Field(
        default_factory=dict,
        description="JSON Schema of the action's parameters, at most 2,000 characters, without patterns and references.",
    )

    @field_validator("params")
    @classmethod
    def _checkable(cls, value: dict) -> dict:
        text = json.dumps(value)
        # Both are worked out on this server, where a slow one stops every user.
        if len(text) > 2000 or any(word in text for word in ('"pattern', '"$ref"', '"$dynamicRef"', '"$recursiveRef"')):
            raise ValueError("the schema is too long or uses a pattern or a reference")
        return value


class PageAgent(BaseModel):
    """An assistant that lives on the page on screen: it knows what the page holds, changes it
    with the user watching and asks them itself. ask_agent hands it a request."""

    id: str = Field(max_length=64)
    name: str = Field(default="", max_length=60)
    description: str = Field(default="", max_length=400)


class Page(BaseModel):
    """What is on screen. A hint only: it gives no access and proves nothing."""

    route_id: str = Field(default="", max_length=100)
    title: str = Field(default="", max_length=200, description="What the page calls itself, e.g. the name of what it shows.")
    path: str = Field(default="", max_length=500)
    kn_id: str | None = Field(default=None, max_length=128)
    project_id: str | None = Field(default=None, max_length=128)
    selection: list[Selected] = Field(
        default_factory=list, max_length=20, description="What is selected on the page or was mentioned in the message."
    )
    dirty: bool = Field(default=False, description="Whether the page holds unsaved edits.")
    timezone: str = Field(default="Asia/Shanghai", max_length=64, description="IANA name of the browser's time zone.")
    actions: list[PageAction] = Field(default_factory=list, max_length=8)
    agents: list[PageAgent] = Field(default_factory=list, max_length=4)

    @field_validator("timezone")
    @classmethod
    def _known(cls, value: str) -> str:
        try:
            ZoneInfo(value)
        except (ValueError, OSError):
            raise ValueError("the time zone is not known") from None
        return value

    def described(self) -> str:
        """The page as the model reads it, cut to size: the actions go first, its Agents stay."""
        shown = self.model_dump(mode="json", exclude_defaults=True, exclude={"path", "timezone"})
        for part in (None, "actions", "selection"):
            shown.pop(part, None)
            text = json.dumps(shown, ensure_ascii=False)
            if len(text) <= _PAGE_CHARS:
                break
        return text


@dataclass(frozen=True)
class Destination:
    purpose: str
    params: tuple[str, ...] = ()
    edition: str = "community"
    # What the assistant of that page does, for ask_agent once the user is there.
    agent: str = ""
    # What may be named besides, with the values it takes; none listed: any.
    optional: Mapping[str, tuple[str, ...]] = field(default_factory=dict)

    def served(self) -> bool:
        return {
            "community": lambda: True,
            "professional": extension.professional,
            "enterprise": extension.enterprise,
        }[self.edition]()

    def wrong(self, params: Any) -> str | None:
        """What is wrong with the parameters named for this page, or None."""
        if not isinstance(params, dict) or not all(isinstance(value, str) and value for value in params.values()):
            return "The parameters are texts, and none of them is empty."
        if not set(self.params) <= set(params) <= {*self.params, *self.optional}:
            return f"This page takes exactly these parameters: {self.signature() or 'none'}."
        for name, values in self.optional.items():
            if values and params.get(name, values[0]) not in values:
                return f"{name} is one of: {', '.join(values)}."
        return None

    def signature(self) -> str:
        named = [f"{name}?" + (f"={'|'.join(values)}" if values else "") for name, values in self.optional.items()]
        return ", ".join([*self.params, *named])


_KN = ("kn_id",)
# Page ids are part of the contract with Studio: they keep their meaning.
DESTINATIONS = {
    "home": Destination("home page"),
    "data-connect": Destination(f"data source connections ({PAGES['data-connect']})"),
    "data-connect.new": Destination("form for a new data source connection"),
    "data-catalog": Destination(f"data catalog ({PAGES['data-catalog']})"),
    "data-catalog.catalog": Destination("one catalog and its resources", ("catalog_id",)),
    "data-catalog.resource": Destination(
        "one table or view of the catalog", ("resource_id",),
        agent="works out names and descriptions for the table and its fields, which the user picks from",
        optional={"tab": ("detail", "preview", "index", "semantic-understanding")},
    ),
    "task-management": Destination(
        f"scan and index build tasks ({PAGES['task-management']})", optional={"tab": ("discover", "index-build", "semantic-understanding")}
    ),
    "knowledge-network": Destination(f"list of knowledge networks ({PAGES['knowledge-network']})"),
    "kn.overview": Destination("one knowledge network's overview", _KN),
    "kn.object-types": Destination(f"its object types ({PAGES['kn.object-types']})", _KN),
    "kn.object-type": Destination(
        "one object type", ("kn_id", "object_type_id"),
        optional={"tab": ("overview", "properties", "data", "related")},
    ),
    "kn.relation-types": Destination(f"its relation types ({PAGES['kn.relation-types']})", _KN),
    "kn.relation-type": Destination("one relation type", ("kn_id", "relation_type_id")),
    "kn.concept-groups": Destination(f"its concept groups ({PAGES['kn.concept-groups']})", _KN),
    "kn.metrics": Destination(f"its metrics ({PAGES['kn.metrics']})", _KN, "professional"),
    "kn.metric": Destination("one metric", ("kn_id", "metric_id"), "professional"),
    "kn.metric-create": Destination(
        "form for a new metric of one object type", ("kn_id", "objectTypeId"), "professional",
        "designs the metric from what the user wants to measure",
    ),
    "kn.action-types": Destination(f"its action types ({PAGES['kn.action-types']})", _KN, "professional"),
    "kn.event-classes": Destination(f"its event classes ({PAGES['kn.event-classes']})", _KN, "professional"),
    "kn.business-rules": Destination(
        f"its business knowledge ({PAGES['kn.business-rules']}): rules and terms", _KN, "professional",
        "takes rules and terms out of a text or an attached file, and turns a rule into configuration",
    ),
    "kn.graph": Destination("its concept graph", _KN),
    "kn.qa": Destination(f"smart Q&A over it ({PAGES['kn.qa']})", _KN),
    "kn.graph-explorer": Destination(
        f"explorer of its data as a graph ({PAGES['kn.graph-explorer']})", _KN, "enterprise",
        "finds what is connected with what, and puts it on the canvas as a graph, table or chart",
    ),
    "kn.cypher": Destination(
        "Cypher queries over it", _KN, agent="writes, explains and corrects the query in the editor"
    ),
    "kn.versions": Destination(f"its versions ({PAGES['kn.versions']})", _KN, "professional"),
    "kn.permissions": Destination(f"its permissions ({PAGES['kn.permissions']})", _KN, "enterprise"),
    "kn.develop": Destination(f"how to call it from outside ({PAGES['kn.develop']})", _KN),
    "kn.action-control": Destination(
        f"who must approve which of its actions ({PAGES['kn.action-control']})", _KN, "enterprise"
    ),
    "kn.evals": Destination(
        f"its evaluations ({PAGES['kn.evals']})", _KN, "professional",
        "runs a test set, says which cases failed and why, repairs the network and runs them again, designs new cases",
        {"suite_id": ()},
    ),
    "model-resources.models": Destination(f"models ({PAGES['model-resources.models']})", optional={"tab": ("llm", "small-model")}),
    "model-resources.statistics": Destination("model usage statistics"),
    "model-resources.quotas": Destination("model quotas"),
    "observability.traces": Destination(f"traces ({PAGES['observability.traces']})"),
    "observability.logs": Destination(f"logs ({PAGES['observability.logs']})"),
    "observability.business-provenance": Destination(f"business provenance ({PAGES['observability.business-provenance']})", (), "enterprise"),
    "observability.settings": Destination("what traces keep, for administrators"),
    "account.permission-requests": Destination(
        f"requests for access ({PAGES['account.permission-requests']}): those the user decides on, their own, those decided",
        optional={"tab": ("todo", "mine", "reviewed")},
    ),
    "account.profile": Destination("the user's own profile"),
    "account.api-keys": Destination("the user's own API keys"),
    "account.security": Destination("the user's own password and sign-in"),
    "account.notifications": Destination("the user's own notification settings: what the bell shows, reminders by email and Feishu"),
    "subscription": Destination(f"the edition in use and what the others add ({PAGES['subscription']})"),
    "system.users": Destination(f"users, for administrators ({PAGES['system.users']})"),
    "system.roles": Destination(f"roles, for administrators ({PAGES['system.roles']})"),
    "system.authorizations": Destination(f"authorizations, for administrators ({PAGES['system.authorizations']})"),
    "system.license": Destination(f"licence, for administrators ({PAGES['system.license']})"),
    "system.sso": Destination(f"single sign-on, for administrators ({PAGES['system.sso']})", (), "enterprise"),
    "system.audit": Destination(f"audit log, for administrators ({PAGES['system.audit']})"),
    "system.access-addresses": Destination(f"addresses the platform is opened under, for administrators ({PAGES['system.access-addresses']})"),
    "system.agent-config": Destination(f"models and prompts of the platform's Agents, for administrators ({PAGES['system.agent-config']})"),
    "api-keys": Destination("API keys of applications (API Key)"),
    "knowledge-base": Destination(f"document knowledge bases ({PAGES['knowledge-base']})", (), "professional"),
    "knowledge-base.connections": Destination("connections knowledge bases read documents from", (), "professional"),
    "app-center": Destination(f"apps the user can open ({PAGES['app-center']})", (), "enterprise"),
    "app-center.app": Destination(
        "one app as its users see it", ("app_id",), "enterprise",
        "answers from the app's own data, filters it and moves between its pages",
    ),
    "execution-factory": Destination(
        f"toolboxes, functions, MCP servers and Skills ({PAGES['execution-factory']})", (), "professional"
    ),
    "execution-factory.toolbox": Destination("one toolbox and its tools", ("box_id",), "professional"),
    "execution-factory.mcp": Destination("one MCP server", ("mcp_id",), "professional"),
    "execution-factory.skill": Destination("one Skill", ("skill_id",), "professional"),
    "execution-factory.catalog": Destination("catalogue of capabilities to add", (), "professional"),
    "execution-factory.sandbox-runtime": Destination(f"where functions run ({PAGES['execution-factory.sandbox-runtime']})", (), "professional"),
    "bkn-project": Destination(f"knowledge network construction projects ({PAGES['bkn-project']})", (), "professional"),
    "bkn-project.construction": Destination(
        "one construction project", ("construction_id",), "professional",
        "everything in the project: how it stands, goals and documents, sources and their descriptions, concepts and "
        "records taken from files, builds and what failed in them, the draft and what changed, relations, metrics, "
        "actions, scenarios, verification, whether it can be published",
    ),
    "execution-factory.function-new": Destination(
        f"form for a new function ({PAGES['execution-factory.function-new']})", (), "professional", "writes the function and describes its parameters"
    ),
    "workshop": Destination(
        f"Workshop apps ({PAGES['workshop']})", (), "enterprise", "makes a new app from what the user describes and builds it"
    ),
    "workshop.app": Destination(
        "one app in the builder", ("app_id",), "enterprise",
        "builds and changes the app: pages, components, data queries",
    ),
    "workshop.analyses": Destination(
        f"analysis canvases ({PAGES['workshop.analyses']})", (), "enterprise", "opens a new canvas and analyses a question on it"
    ),
    "workshop.analysis": Destination(
        "one analysis canvas", ("analysis_id",), "enterprise",
        "follows relations, computes and draws charts on the canvas, plays through what-if plans, writes the report",
    ),
    "workshop.whatifs": Destination(
        f"what-if plans ({PAGES['workshop.whatifs']})", (), "enterprise", "opens a new what-if plan and compares the ways to act"
    ),
}


def link_to(page_id: str, **params: str) -> str:
    """A link of an answer: the user's page makes the address of it."""
    return f"page:{page_id}?{urlencode(params)}"


def link_of(params: Mapping[str, Any]) -> str | None:
    """The link to the first page that is about just this, if there is one."""
    for page_id, page in DESTINATIONS.items():
        if page.params and set(page.params) == set(params) and page.served():
            return link_to(page_id, **params)
    return None


def directory() -> str:
    """The pages this deployment serves, a line each, and in short what other editions add:
    the assistant is to say what is missing, not that there is no such thing."""
    lines, others = [], {}
    for page_id, page in DESTINATIONS.items():
        if page.served():
            lines.append(
                f"- {page_id}{f'({named})' if (named := page.signature()) else ''}: {page.purpose}"
                f"{'. Its assistant ' + page.agent if page.agent else ''}"
            )
        elif page.params in ((), _KN):
            others.setdefault(page.edition, []).append(page.purpose)
    lines += [f"Only in the {edition} edition, so not here: {'; '.join(have)}" for edition, have in others.items()]
    return "\n".join(lines)
