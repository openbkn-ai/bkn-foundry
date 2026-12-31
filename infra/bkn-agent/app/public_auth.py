# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Credential and resource checks for the public execution routes only."""

from dataclasses import replace

import aiohttp
from fastapi import Depends, HTTPException, Request
from fastapi.security import HTTPAuthorizationCredentials, HTTPBearer

from app import dao, observability
from app.auth import Account, Delegation
from app.commons import locale
from app.config import config
from app.errors import err
from app.extension import (
    APP_BUILDER_AGENT_ID, ASSISTANT_AGENT_ID, ASSISTANT_WORKER_AGENT_ID, PAGE_AGENT_ID, PROJECT_CHAT_AGENT_ID, enterprise,
    professional,
)


async def _post(url: str, **kwargs) -> dict:
    try:
        async with aiohttp.ClientSession(
            timeout=aiohttp.ClientTimeout(total=10)
        ) as client:
            async with client.post(
                url,
                headers=locale.internal_request_headers(
                    observability.outbound_headers()
                ),
                allow_redirects=False,
                **kwargs,
            ) as response:
                if response.status != 200:
                    raise err(503, "BknAgent.Execution.Unavailable")
                result = await response.json()
                if not isinstance(result, dict):
                    raise ValueError("invalid identity/authorization response")
                return result
    except (aiohttp.ClientError, TimeoutError, ValueError):
        raise err(503, "BknAgent.Execution.Unavailable") from None


def _set_subject(request: Request, account: Account | None) -> None:
    ctx = observability.current_context()
    if ctx is not None:
        ctx = replace(
            ctx,
            account_id=account.account_id if account else None,
            account_type=account.account_type if account else None,
            application_principal_id=None,
            effective_subject_type=None,
            effective_subject_id=None,
            # The grant an execution credential was verified under, for the trace to
            # tell work done for a person in a background run from their own.
            delegation_id=(
                account.delegation.delegation_id
                if account and account.delegation
                else None
            ),
        )
        observability.set_context(ctx)
        request.state.bkn_trace_context = ctx


_bearer = HTTPBearer(auto_error=False)


async def get_public_account(
    request: Request,
    _credentials: HTTPAuthorizationCredentials | None = Depends(_bearer),
) -> Account:
    """A sign-in or an AppKey. An execution credential is refused here: it
    acts only on the execution routes, through get_execution_account."""
    return await _verify(request, delegated=False)


async def get_execution_account(
    request: Request,
    _credentials: HTTPAuthorizationCredentials | None = Depends(_bearer),
) -> Account:
    """As get_public_account, and also an execution credential bkn-safe issued
    for a background run: it acts for the person who issued it, and the
    account carries the network and Agent the run is held to."""
    return await _verify(request, delegated=True)


def _delegation(info: dict) -> Delegation:
    fields = [info.get(key) for key in ("delegation_id", "kn_id", "agent_id")]
    if not all(isinstance(value, str) and value and value == value.strip() for value in fields):
        raise err(401, "BknAgent.Auth.TokenRequired")
    return Delegation(*fields)


async def _verify(request: Request, *, delegated: bool) -> Account:
    # Middleware captures headers before authentication. Do not send unverified
    # caller identity or attribution even to the introspection service.
    _set_subject(request, None)
    authorization = request.headers.get("authorization", "")
    parts = authorization.split()
    if len(parts) != 2 or parts[0].lower() != "bearer":
        raise err(401, "BknAgent.Auth.TokenRequired")
    token = parts[1]
    delegation = None
    if token.startswith("bex_"):
        if not delegated:
            raise err(401, "BknAgent.Auth.TokenRequired")
        info = await _post(
            f"{config.BKN_SAFE_BASE}/execution-grants/introspect", json={"token": token}
        )
        if info.get("active") is not True:
            raise err(401, "BknAgent.Auth.TokenRequired")
        delegation = _delegation(info)
        # bkn-safe issues execution credentials to people only.
        account_type = "user" if info.get("account_type") not in (None, "", "app") else None
    elif token.startswith("bak_"):
        info = await _post(
            f"{config.BKN_SAFE_BASE}/api-keys/introspect", json={"token": token}
        )
        kind = info.get("account_type")
        if not isinstance(kind, str) or not kind:
            raise err(401, "BknAgent.Auth.TokenRequired")
        # Match Context Loader: bkn-safe calls an ordinary user "other";
        # all non-app owners resolve to the same person-like execution subject.
        account_type = "app" if kind == "app" else "user"
    else:
        info = await _post(
            f"{config.HYDRA_ADMIN_BASE}/admin/oauth2/introspect", data={"token": token}
        )
        extension = info.get("ext") or {}
        if not isinstance(extension, dict):
            raise err(503, "BknAgent.Execution.Unavailable")
        visitor = extension.get("visitor_type")
        if visitor is not None and not isinstance(visitor, str):
            raise err(401, "BknAgent.Auth.TokenRequired")
        account_type = (
            "app"
            if info.get("client_id") and info.get("sub") == info["client_id"]
            else {"realname": "user", "business": "app"}.get(visitor)
        )
    subject = info.get("sub")
    if (
        info.get("active") is not True
        or not isinstance(subject, str)
        or not subject.strip()
        or subject != subject.strip()
        or not account_type
    ):
        raise err(401, "BknAgent.Auth.TokenRequired")
    # Downstream handlers see the same verified identity, never header aliases
    # supplied by a browser. The Authorization header itself is forwarded intact.
    headers = [
        (key, value)
        for key, value in request.scope["headers"]
        if key.lower()
        not in {
            b"x-account-id",
            b"x-account-type",
            b"user_id",
            b"x-bkn-application-principal-id",
            b"x-bkn-effective-subject-type",
            b"x-bkn-effective-subject-id",
            b"x-bkn-delegation-id",
        }
    ]
    headers.extend(
        [
            (b"x-account-id", subject.encode()),
            (b"x-account-type", account_type.encode()),
            (b"user_id", subject.encode()),
        ]
    )
    request.scope["headers"] = headers
    # Request.headers was already read above; invalidate its cached view too.
    if hasattr(request, "_headers"):
        del request._headers
    account = Account(subject, account_type, delegation)
    _set_subject(request, account)
    return account


# Built-in Agents admitted on the public surface, including Eval, analysis writing
# and the Workshop task analysis.
PUBLIC_AGENT_IDS = frozenset(
    {
        "studio_smart_qa",
        "eval_assistant",
        "cypher_generation",
        "graph_explorer",
        "analysis_writer",
        "task_analysis_assistant",
    }
)

# Agents seeded by the core migrations, in display order. System Admin lists
# and edits these only; creating Agents is not a product operation.
CORE_BUILTIN_AGENT_IDS = (
    "studio_smart_qa",
    "cypher_generation",
    "catalog-semantic-understanding",
    "resource-semantic-understanding",
    ASSISTANT_AGENT_ID,
    ASSISTANT_WORKER_AGENT_ID,
)

# Agents an edition seeds through its own migrations: the Agents behind
# Professional and Enterprise features, whose code and prompts are in the
# enterprise repository, and the BKN project Agents. The core does not seed
# them (rows it seeded before 0.3.0 are kept); it reserves their ids so that,
# when present, they are built-in too: listed in System Admin, never deleted
# and never unpublished.
EDITION_RESERVED_AGENT_IDS = (
    "eval_assistant",
    "graph_explorer",
    "analysis_writer",
    "whatif_planner",
    "whatif_builder",
    "whatif_game",
    "object_metric_designer",
    "business_knowledge_assistant",
    "handling_inputs_assistant",
    "task_analysis_assistant",
    "business_provenance_claim_attribution",
    "business_provenance_optimizer",
    "bkn-project-requirements",
    "bkn-project-answer-judge",
    "bkn-project-ontology-ask",
    "bkn-project-draft-naming",
    "bkn-project-concept-extraction",
    "bkn-project-document-extraction",
    "bkn-project-document-ask",
    PROJECT_CHAT_AGENT_ID,
    "ontology_optimizer",
    APP_BUILDER_AGENT_ID,
    PAGE_AGENT_ID,
)

# Every built-in Agent id, core first. The protections and the System Admin
# list use this; an id that is not seeded in a deployment is skipped.
BUILTIN_AGENT_IDS = CORE_BUILTIN_AGENT_IDS + EDITION_RESERVED_AGENT_IDS

# Built-in Agents behind Community features: Smart QA, Cypher generation,
# Vega's semantic understanding, the global assistant and its worker.
COMMUNITY_AGENT_IDS = frozenset(
    {
        "studio_smart_qa",
        "cypher_generation",
        "catalog-semantic-understanding",
        "resource-semantic-understanding",
        ASSISTANT_AGENT_ID,
        ASSISTANT_WORKER_AGENT_ID,
    }
)

# Every other built-in Agent serves a Professional feature or above: Eval,
# object metric design, the graph explorer, business provenance and BKN
# projects. A new built-in Agent is Professional until it is listed above.
# Business provenance, the what-ifs and the Workshop are Enterprise features: their Agents
# are gated at Enterprise (below).
# Every edition keeps their rows, so their configuration survives an upgrade or
# a licence change; below Professional they answer as missing on every route.
PROFESSIONAL_AGENT_IDS = frozenset(BUILTIN_AGENT_IDS) - COMMUNITY_AGENT_IDS

# The Agents behind Enterprise features, the what-if stages, the Workshop task
# analysis, app builder and page Agent, and business provenance: below Enterprise
# they answer as missing on every route as well.
ENTERPRISE_AGENT_IDS = frozenset(
    {
        "whatif_planner",
        "whatif_builder",
        "whatif_game",
        "task_analysis_assistant",
        "business_provenance_claim_attribution",
        "business_provenance_optimizer",
        APP_BUILDER_AGENT_ID,
        PAGE_AGENT_ID,
    }
)


def builtin_served(agent_id: str) -> bool:
    """Whether this deployment serves the built-in Agent now. The licence is
    asked on every call, so a change takes effect without a restart."""
    if agent_id in ENTERPRISE_AGENT_IDS:
        return enterprise()
    return agent_id not in PROFESSIONAL_AGENT_IDS or professional()


def unserved_agent_ids() -> frozenset[str]:
    """The built-in Agents this deployment does not serve now."""
    if not professional():
        return PROFESSIONAL_AGENT_IDS
    return frozenset() if enterprise() else ENTERPRISE_AGENT_IDS


async def get_served_agent(session, agent_id: str):
    """The Agent, or None when it does not exist or this deployment does not
    serve it. Lookups by id go through here, so an Agent that is not served
    answers as missing on every route."""
    if not builtin_served(agent_id):
        return None
    return await dao.get_agent(session, agent_id)


async def authorize(account: Account, checks: list[dict]) -> None:
    """Every check must be explicitly allowed; any gap fails closed."""
    result = await _post(
        f"{config.BKN_SAFE_BASE}/authz/checks",
        json={"accessor_id": account.account_id, "checks": checks},
    )
    decisions = result.get("results")
    if not isinstance(decisions, list) or len(decisions) != len(checks):
        raise err(503, "BknAgent.Execution.Unavailable")
    for check in checks:
        matching = [
            d
            for d in decisions
            if isinstance(d, dict)
            and d.get("resource_type") == check["resource"]["type"]
            and d.get("resource_id") == check["resource"]["id"]
            and d.get("operation") == check["operation"]
        ]
        if len(matching) != 1:
            raise err(503, "BknAgent.Execution.Unavailable")
        if matching[0].get("allowed") is not True:
            raise err(403, "BknAgent.Execution.Forbidden")
    if result.get("allowed") is not True:
        raise err(403, "BknAgent.Execution.Forbidden")


def _network_check(kn_id: str, operation: str) -> dict:
    return {
        "resource": {"type": "knowledge_network", "id": kn_id},
        "operation": operation,
    }


# The public surface runs built-in Agents only, and each one works inside one
# knowledge network under the caller's identity. Access therefore follows the
# network's authorization alone: there is no separate permission on the Agent.
async def authorize_execution(account: Account, kn_id: str) -> None:
    await authorize(account, [_network_check(kn_id, "view_detail")])


async def authorize_network_setting(account: Account, kn_id: str, *, write: bool) -> None:
    """Reading a network's Q&A setting needs view_detail; changing it needs the
    network's existing modify operation, so whoever maintains the network
    maintains its Q&A configuration."""
    await authorize(account, [_network_check(kn_id, "modify" if write else "view_detail")])


# Changing a built-in Agent is a platform administration operation registered in
# bkn-safe as admin-agent:manage (type level, like admin-client and
# admin-license); super-admin holds it through its global grant.
_AGENT_ADMIN_CHECK = {"resource": {"type": "admin-agent", "id": "*"}, "operation": "manage"}


async def can_manage_agents(account: Account) -> bool:
    """Whether the caller may change built-in Agents. A refusal is an answer;
    an unavailable bkn-safe still fails the request."""
    try:
        await authorize(account, [_AGENT_ADMIN_CHECK])
    except HTTPException as exc:
        if exc.status_code == 403:
            return False
        raise
    return True
