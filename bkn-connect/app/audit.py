# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Records for the platform's audit: who created, changed, authorized or deleted a connection.

They go to Kafka. The change is already made when a record is sent, so a record that cannot be sent
is lost and logged; it does not fail the request. A record names the connection and never says
anything about its credential. The audit accepts only what is registered for the source
``bkn-connect`` in the registry of bkn-docs.
"""

from __future__ import annotations

import json
import logging
import math
import time
import uuid
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
from datetime import UTC, datetime
from typing import Any

from fastapi import Request
from sqlalchemy.engine import Row

from . import config
from .errors import FORBIDDEN
from .locale.audit import SUMMARIES
from .peers import Peers
from .resource_types import RESOURCE_TYPES

log = logging.getLogger("bkn_connect")

TOPIC = "openbkn.audit.v1"
SOURCE = "bkn-connect"
VERSION = "1.0"
# How long Kafka may take for a record, in seconds.
DELIVERY = 10

CREATE = "create"
DELETE = "delete"
REPLACE_CREDENTIAL = "replace_credential"
UPDATE_CLIENT = "update_client"
AUTHORIZE = "authorize"
REVOKE = "revoke"


@dataclass(frozen=True)
class Actor:
    id: str
    type: str
    auth_method: str


def user(user_id: str) -> Actor:
    """Signed in here."""
    return Actor(user_id, "user", "oauth")


def sent_by(service: str, account: str | None) -> Actor:
    """The account a calling service names, or the service when it acts on its own."""
    return Actor(account, "user", "service") if account else Actor(service, "service_account", "service")


class Audit:
    """Without a ``producer`` it does nothing."""

    def __init__(self, peers: Peers, producer: Any = None, environment: str = ""):
        self._peers = peers
        self._producer = producer
        self._environment = environment
        # Looking up a name and waiting for Kafka are not the caller's time.
        self._worker = ThreadPoolExecutor(1, "audit")
        self._end = math.inf

    def record(self, request: Request, actor: Actor, action: str, connection: Row, status: int) -> None:
        if self._producer is None:
            return
        denied, trace_id = status == 403, request.state.trace_id
        record = {
            "schema_version": VERSION,
            "event_id": str(uuid.uuid4()),
            "source_id": SOURCE,
            "category": "audit.admin",
            "event_name": "bkn_connect.operation.observed",
            "occurred_at": datetime.now(UTC).isoformat(timespec="milliseconds").replace("+00:00", "Z"),
            "actor": {
                "id": actor.id,
                "type": actor.type,
                "auth_method": actor.auth_method,
                "effective_subject": actor.id,
            },
            "target": {
                "type": "connection",
                "id": connection.f_connection_id,
                "name": connection.f_name,
            },
            "outcome": "denied" if denied else "success",
            "http_status": status,
            "scope": {
                "business_module": RESOURCE_TYPES[connection.f_type].audit_module,
                "environment": self._environment,
                "platform_scope": True,
                "knowledge_network_ids": [],
            },
            "request_context": {"source_channel": "api", "transport": "http", "method": request.method},
            "correlation": {"request_id": trace_id, "trace_id": trace_id},
            "summary": SUMMARIES[action].format(connection.f_name),
            "facts": {"action": action, "decision": "denied" if denied else "allowed"},
        }
        if denied:
            record["failure_code"] = FORBIDDEN
        self._worker.submit(self._send, record)

    def _send(self, record: dict[str, Any]) -> None:
        problems = []
        if time.monotonic() < self._end:
            self._deliver(record, problems)
        else:
            problems.append("stopped")
        if problems:
            log.error(
                "audit record lost: %s of connection %s by %s: %s trace_id=%s",
                record["facts"]["action"],
                record["target"]["id"],
                record["actor"]["id"],
                problems[0],
                record["correlation"]["trace_id"],
            )

    def _deliver(self, record: dict[str, Any], problems: list[str]) -> None:
        actor, target = record["actor"], record["target"]
        try:
            actor["display_name_snapshot"] = self._peers.names([actor["id"]])[actor["id"]]
        except Exception:
            pass  # The id is enough to find out who it was.
        try:
            self._producer.produce(
                TOPIC,
                key="\x1f".join((SOURCE, target["type"], target["id"])).encode(),
                value=json.dumps(record, ensure_ascii=False, separators=(",", ":")).encode(),
                headers=[("bkn-audit-schema-version", VERSION.encode())],
                on_delivery=lambda error, _: problems.append(error.name()) if error else None,
            )
            if self._producer.flush(DELIVERY + 1):
                problems.append("timeout")
        except Exception as exc:
            problems.append(type(exc).__name__)

    def close(self) -> None:
        """Send what is left, but do not begin with another one after ``DELIVERY``: Kubernetes kills
        a pod that takes 30 seconds to stop, and then the losses would not be in the log."""
        self._end = time.monotonic() + DELIVERY
        self._worker.shutdown()


def connect(settings: config.Audit | None, peers: Peers) -> Audit:
    if settings is None:
        log.warning("BKN_AUDIT_KAFKA_BROKERS is not set: changes of connections are not audited")
        return Audit(peers)
    # Only here: a deployment without it does not load the library.
    from confluent_kafka import Producer

    producer = Producer(
        {
            "bootstrap.servers": settings.brokers,
            "security.protocol": "SASL_PLAINTEXT",
            "sasl.mechanism": "PLAIN",
            "sasl.username": settings.username,
            "sasl.password": settings.password,
            "message.timeout.ms": DELIVERY * 1000,
            # The default, a tenth of it, fills the log when Kafka refuses the account.
            "reconnect.backoff.ms": 1000,
        }
    )
    return Audit(peers, producer, settings.environment)
