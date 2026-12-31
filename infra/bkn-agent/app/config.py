import os


def _env(name: str, default: str) -> str:
    v = os.getenv(name)
    return v if v not in (None, "") else default


class Config:
    HOST = _env("BKN_AGENT_HOST", "0.0.0.0")
    PORT = int(_env("BKN_AGENT_PORT", "30800"))

    # The shared openbkn database, following the platform RDS* convention.
    RDS_HOST = _env("RDSHOST", "127.0.0.1")
    RDS_PORT = int(_env("RDSPORT", "3306"))
    RDS_DBNAME = _env("RDSDBNAME", "openbkn")
    RDS_USER = _env("RDSUSER", "root")
    RDS_PASS = _env("RDSPASS", "password")

    # Model surface: the in-cluster private route of mf-model-api, OpenAI
    # compatible. An empty model means the system default model.
    MF_MODEL_API_PRIVATE_BASE = _env(
        "MF_MODEL_API_PRIVATE_BASE",
        "http://mf-model-api:9898/api/private/mf-model-api/v1",
    )
    MF_MODEL_MANAGER_PUBLIC_BASE = _env(
        "MF_MODEL_MANAGER_PUBLIC_BASE",
        "http://mf-model-manager:9898/api/mf-model-manager/v1",
    )
    HYDRA_ADMIN_BASE = _env("HYDRA_ADMIN_BASE", "http://bkn-safe-hydra-admin:4445")
    BKN_SAFE_BASE = _env("BKN_SAFE_BASE", "http://bkn-safe:3000/api/safe/v1")

    DEFAULT_MODEL = _env("BKN_AGENT_DEFAULT_MODEL", "")

    # Possession proof for the deployment-managed provenance owner. Normal
    # internal callers keep using the established /in identity headers; the
    # fixed high-value owner additionally requires this chart-managed secret.

    # The Context Loader MCP surface. A ToolRef with type=context_loader loads
    # from here, so no URL has to be hard-coded in the agent definition; a
    # hard-coded one would stop the definition from moving between
    # environments.
    #
    # This is the *public* surface of Context Loader: it runs
    # middlewareIntrospectVerify and accepts only a real credential (an OAuth
    # access token or a bak_ AppKey), not the /in style x-account-id header
    # identity. The caller must therefore forward the end user's token for this
    # path to work at all.
    CONTEXT_LOADER_MCP_URL = _env(
        "CONTEXT_LOADER_MCP_URL",
        "http://agent-retrieval:30779/api/agent-retrieval/v1/mcp/",
    )
    # The only credential is the token forwarded by the caller; see
    # auth.caller_token. There is deliberately no service-credential fallback:
    # standing in with a service AppKey would show Context Loader the issuer
    # instead of the real caller and collapse per-user authorization on the
    # spot. Without a token the CL tools are simply not loaded.
    CONTEXT_LOADER_MCP_TIMEOUT_S = float(_env("CONTEXT_LOADER_MCP_TIMEOUT_S", "30"))

    # Evidence events use the Kafka producer. Business evidence artifacts remain
    # on their independent HTTP endpoint until the artifact contract migrates.
    BKN_TRACE_ARTIFACT_INGEST_URL = _env("BKN_TRACE_ARTIFACT_INGEST_URL", "")
    BKN_TRACE_ARTIFACT_INGEST_TOKEN = _env("BKN_TRACE_ARTIFACT_INGEST_TOKEN", "")
    BKN_TRACE_ARTIFACT_TIMEOUT_S = float(_env("BKN_TRACE_ARTIFACT_TIMEOUT_S", "3"))
    BKN_TRACE_ARTIFACT_MAX_ATTEMPTS = int(_env("BKN_TRACE_ARTIFACT_MAX_ATTEMPTS", "3"))
    BKN_TRACE_ARTIFACT_RETRY_BACKOFF_S = float(
        _env("BKN_TRACE_ARTIFACT_RETRY_BACKOFF_S", "0.1")
    )
    BKN_TRACE_MODEL_SOURCE_LIMIT = int(_env("BKN_TRACE_MODEL_SOURCE_LIMIT", "20"))

    # checkpointer: memory | mysql
    CHECKPOINTER_BACKEND = _env("CHECKPOINTER_BACKEND", "mysql")
    # Tables are created solely by migrations/bkn-agent/, run by
    # core-data-migrator. Only a development environment lets the saver create
    # its own tables at runtime.
    CHECKPOINTER_ALLOW_RUNTIME_DDL = _env("CHECKPOINTER_ALLOW_RUNTIME_DDL", "false").lower() == "true"

    # Default execution limits; agent.limits may override them.
    DEFAULT_MAX_TURNS = int(_env("BKN_AGENT_MAX_TURNS", "25"))
    DEFAULT_TIMEOUT_S = int(_env("BKN_AGENT_TIMEOUT_S", "300"))
    # An execution stream quiet this long gets an SSE comment line, so a proxy that closes idle
    # connections (60 or 180 seconds) does not cut a run that is still thinking or calling a tool.
    SSE_HEARTBEAT_S = float(_env("BKN_AGENT_SSE_HEARTBEAT_S", "15"))
    # The time zone the assistant's days begin in: daily usage and daily limits.
    ASSISTANT_TIMEZONE = _env("BKN_AGENT_ASSISTANT_TIMEZONE", "Asia/Shanghai")
    # Tokens the assistant may use for one user on one day; 0 sets no limit.
    ASSISTANT_DAILY_TOKENS = int(_env("BKN_AGENT_ASSISTANT_DAILY_TOKENS", "0"))
    # Background runs the assistant sends out: at a time for one user and in all, for one
    # user in a day, in one request, and the limits of one run, not counting the time it waits.
    ASSISTANT_RUNS_PER_USER = int(_env("BKN_AGENT_ASSISTANT_RUNS_PER_USER", "3"))
    ASSISTANT_RUNS_TOTAL = int(_env("BKN_AGENT_ASSISTANT_RUNS_TOTAL", "6"))
    ASSISTANT_RUNS_PER_DAY = int(_env("BKN_AGENT_ASSISTANT_RUNS_PER_DAY", "50"))
    ASSISTANT_RUNS_PER_REQUEST = int(_env("BKN_AGENT_ASSISTANT_RUNS_PER_REQUEST", "5"))
    ASSISTANT_RUN_TIMEOUT_S = int(_env("BKN_AGENT_ASSISTANT_RUN_TIMEOUT_S", "300"))
    ASSISTANT_RUN_TOOL_CALLS = int(_env("BKN_AGENT_ASSISTANT_RUN_TOOL_CALLS", "40"))
    ASSISTANT_RUN_TOKENS = int(_env("BKN_AGENT_ASSISTANT_RUN_TOKENS", "500000"))
    # How long an answer waits for the runs it sent out before it leaves them in the background.
    ASSISTANT_DISPATCH_WAIT_S = float(_env("BKN_AGENT_ASSISTANT_DISPATCH_WAIT_S", "45"))
    # Schedules a user can have on, how often one looks for due ones, and how often a
    # condition is looked at.
    ASSISTANT_SCHEDULES_PER_USER = int(_env("BKN_AGENT_ASSISTANT_SCHEDULES_PER_USER", "10"))
    ASSISTANT_SCHEDULER_TICK_S = float(_env("BKN_AGENT_ASSISTANT_SCHEDULER_TICK_S", "30"))
    ASSISTANT_CONDITION_CHECK_S = int(_env("BKN_AGENT_ASSISTANT_CONDITION_CHECK_S", "900"))
    # The closest two runs of one schedule may follow each other: of a sub-agent, and of improving a network.
    ASSISTANT_SUBAGENT_MIN_INTERVAL_S = int(_env("BKN_AGENT_ASSISTANT_SUBAGENT_MIN_INTERVAL_S", "3600"))
    ASSISTANT_OPTIMIZE_MIN_INTERVAL_S = int(_env("BKN_AGENT_ASSISTANT_OPTIMIZE_MIN_INTERVAL_S", "86400"))
    # Off only when something is wrong with them: watching events and goals, improving networks.
    ASSISTANT_EVENTS_ENABLED = _env("BKN_AGENT_ASSISTANT_EVENTS_ENABLED", "true").lower() == "true"
    ASSISTANT_OPTIMIZER_ENABLED = _env("BKN_AGENT_ASSISTANT_OPTIMIZER_ENABLED", "true").lower() == "true"
    # The model that takes memories out of a conversation; empty for the assistant's own.
    ASSISTANT_MEMORY_MODEL = _env("BKN_AGENT_ASSISTANT_MEMORY_MODEL", "")
    ASSISTANT_MESSAGES_PER_DAY = int(_env("BKN_AGENT_ASSISTANT_MESSAGES_PER_DAY", "50"))
    # Days finished work, confirmations, messages and conversations are kept, and daily usage.
    ASSISTANT_RETENTION_DAYS = int(_env("BKN_AGENT_ASSISTANT_RETENTION_DAYS", "365"))
    ASSISTANT_USAGE_RETENTION_DAYS = int(_env("BKN_AGENT_ASSISTANT_USAGE_RETENTION_DAYS", "400"))

    # bkn-notify, for the assistant's notifications; empty turns them off.
    BKN_NOTIFY_URL = _env("BKN_NOTIFY_URL", "")
    # The public routes of bkn-backend and Vega, called with the user's own credential.
    BKN_BACKEND_BASE = _env("BKN_BACKEND_BASE", "http://bkn-backend-svc:13014/api/bkn-backend/v1")
    VEGA_BACKEND_BASE = _env("VEGA_BACKEND_BASE", "http://vega-backend-svc:13014/api/vega-backend/v1")

    # agent-retrieval's internal routes, called as the account that started a
    # run: a background run (a what-if stage) reads its data through the
    # internal Cypher route, since it outlasts the request that started it.
    AGENT_RETRIEVAL_PRIVATE_BASE = _env(
        "AGENT_RETRIEVAL_PRIVATE_BASE", "http://agent-retrieval:30779/api/agent-retrieval/in/v1"
    )

    @property
    def db_url(self) -> str:
        return (
            f"mysql+aiomysql://{self.RDS_USER}:{self.RDS_PASS}"
            f"@{self.RDS_HOST}:{self.RDS_PORT}/{self.RDS_DBNAME}?charset=utf8mb4"
        )

    @property
    def checkpointer_conn(self) -> str:
        return (
            f"mysql://{self.RDS_USER}:{self.RDS_PASS}"
            f"@{self.RDS_HOST}:{self.RDS_PORT}/{self.RDS_DBNAME}"
        )


config = Config()
