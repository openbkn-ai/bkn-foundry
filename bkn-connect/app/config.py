# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Deployment settings, from environment variables and the key directory.

The keys are files, not environment variables, so they stay out of process listings and pod
descriptions. ``CONNECT_KEYS_DIR`` holds one file ``secret-keys`` (see ``crypto``) and one file per
calling service, named by its service id, with that service's keys separated by commas. The chart
mounts a Secret there; mini keeps the directory on its data volume. Keys are read once, at start.
"""

from __future__ import annotations

import os
import re
from collections.abc import Callable, Mapping
from dataclasses import dataclass, field
from pathlib import Path
from urllib.parse import urlsplit

from sqlalchemy import URL

from .crypto import KeyRing, SecretKeyError
from .outbound import Internal

SECRET_KEYS_FILE = "secret-keys"
SERVICE_ID = re.compile(r"[a-z0-9][a-z0-9-]{0,63}")
MIN_SERVICE_KEY = 32


class ConfigError(Exception):
    """The deployment settings do not allow the service to start."""


@dataclass(frozen=True)
class Audit:
    """Where the records for the platform's audit go."""

    brokers: str
    username: str
    password: str = field(repr=False)
    environment: str


@dataclass(frozen=True)
class Settings:
    database: URL = field(repr=False)
    secret_keys: KeyRing = field(repr=False)
    service_keys: Mapping[str, tuple[str, ...]] = field(repr=False)
    host: str = "0.0.0.0"
    port: int = 8080
    log_level: str = "INFO"
    # Public addresses of the platform's gateway and of Studio; unset, OAuth is not available.
    public_url: str | None = None
    studio_url: str | None = None
    hydra_admin_url: str = "http://bkn-safe-hydra-admin:4445"
    safe_url: str = "http://bkn-safe:3000"
    # Unset, nobody is told when a call fails.
    notify_url: str | None = None
    audit: Audit | None = None
    # The platform's own services, which no address of a connection or of an authorization server may
    # lead to.
    internal_hosts: Internal = Internal()
    # Whether authorization servers can read the description of the platform as an OAuth client.
    client_metadata_document: bool = False

    @property
    def oauth(self) -> bool:
        """Whether users can be sent to an authorization server and find their way back."""
        return bool(self.public_url and self.studio_url)


def load(environ: Mapping[str, str] | None = None) -> Settings:
    env = {k: v.strip() for k, v in (os.environ if environ is None else environ).items()}

    def required(name: str) -> str:
        value = env.get(name)
        if not value:
            raise ConfigError(f"{name} is not set")
        return value

    secret_keys, service_keys = _read_keys(Path(required("CONNECT_KEYS_DIR")))
    return Settings(
        database=URL.create(
            "mysql+pymysql",
            username=required("RDSUSER"),
            password=env.get("RDSPASS") or None,
            host=required("RDSHOST"),
            port=_port(env, "RDSPORT", 3306),
            database=env.get("RDSDBNAME") or "openbkn",
            query={"charset": "utf8mb4"},
        ),
        secret_keys=secret_keys,
        service_keys=service_keys,
        host=env.get("CONNECT_HOST") or "0.0.0.0",
        port=_port(env, "CONNECT_PORT", 8080),
        log_level=_log_level(env),
        public_url=_url(env, "CONNECT_PUBLIC_URL"),
        studio_url=_url(env, "CONNECT_STUDIO_URL"),
        hydra_admin_url=_url(env, "CONNECT_HYDRA_ADMIN_URL") or Settings.hydra_admin_url,
        safe_url=_url(env, "CONNECT_SAFE_URL") or Settings.safe_url,
        # The name other services of the platform use as well.
        notify_url=_url(env, "BKN_NOTIFY_URL"),
        audit=_audit(env, required),
        internal_hosts=_internal_hosts(env),
        client_metadata_document=_client_metadata_document(env),
    )


def _internal_hosts(env: Mapping[str, str]) -> Internal:
    try:
        return Internal.parse(env.get("CONNECT_INTERNAL_HOSTS", ""))
    except ValueError as exc:
        raise ConfigError(
            f"CONNECT_INTERNAL_HOSTS: {exc} is not a name, a domain like *.svc or a network"
        ) from None


def _client_metadata_document(env: Mapping[str, str]) -> bool:
    value = (env.get("CONNECT_CLIENT_METADATA_DOCUMENT") or "false").lower()
    if value not in ("true", "false"):
        raise ConfigError("CONNECT_CLIENT_METADATA_DOCUMENT is not true or false")
    if value == "true" and not (_url(env, "CONNECT_PUBLIC_URL") or "").startswith("https://"):
        # The address of the document is the client id, and has to be an https one.
        raise ConfigError("CONNECT_CLIENT_METADATA_DOCUMENT needs an https CONNECT_PUBLIC_URL")
    return value == "true"


def _audit(env: Mapping[str, str], required: Callable[[str], str]) -> Audit | None:
    # The names other services of the platform use as well.
    if not env.get("BKN_AUDIT_KAFKA_BROKERS"):
        return None
    environment = required("BKN_AUDIT_ENVIRONMENT")
    if environment not in ("development", "test", "staging", "production"):
        raise ConfigError("BKN_AUDIT_ENVIRONMENT is not development, test, staging or production")
    return Audit(
        brokers=required("BKN_AUDIT_KAFKA_BROKERS"),
        username=required("BKN_AUDIT_KAFKA_USERNAME"),
        password=required("BKN_AUDIT_KAFKA_PASSWORD"),
        environment=environment,
    )


def _read_keys(directory: Path) -> tuple[KeyRing, dict[str, tuple[str, ...]]]:
    secret_file = directory / SECRET_KEYS_FILE
    if not secret_file.is_file():
        raise ConfigError(f"the encryption keys are missing: {secret_file} does not exist")
    try:
        secret_keys = KeyRing(secret_file.read_text("utf-8"))
    except SecretKeyError as exc:
        raise ConfigError(f"{secret_file}: {exc}") from None

    service_keys = {}
    # A mounted Secret also has names starting with a dot, which are Kubernetes' own.
    for file in sorted(directory.iterdir()):
        if file.name == SECRET_KEYS_FILE or file.name.startswith(".") or not file.is_file():
            continue
        if not SERVICE_ID.fullmatch(file.name):
            raise ConfigError(f"{file}: the file name is not a service id")
        keys = tuple(k for k in (k.strip() for k in file.read_text("utf-8").split(",")) if k)
        if not keys or any(len(k) < MIN_SERVICE_KEY for k in keys):
            raise ConfigError(f"{file}: a service key needs at least {MIN_SERVICE_KEY} characters")
        service_keys[file.name] = keys
    if not service_keys:
        raise ConfigError(f"no service key is configured: {directory} has no file named by a service id")
    return secret_keys, service_keys


def _port(env: Mapping[str, str], name: str, default: int) -> int:
    value = env.get(name) or str(default)
    if not value.isdecimal() or not 0 < int(value) < 65536:
        raise ConfigError(f"{name} is not a port number")
    return int(value)


def _log_level(env: Mapping[str, str]) -> str:
    level = (env.get("CONNECT_LOG_LEVEL") or "info").upper()
    if level not in ("DEBUG", "INFO", "WARNING", "ERROR"):
        raise ConfigError("CONNECT_LOG_LEVEL is not debug, info, warning or error")
    return level


def _url(env: Mapping[str, str], name: str) -> str | None:
    value = (env.get(name) or "").rstrip("/")
    if not value:
        return None
    parts = urlsplit(value)
    if parts.scheme not in ("http", "https") or not parts.hostname or parts.query or parts.fragment:
        raise ConfigError(f"{name} is not an http or https address without query and fragment")
    return value
