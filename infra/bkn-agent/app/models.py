from typing import Annotated, Any, Literal, Optional

from jsonschema.exceptions import SchemaError
from jsonschema.validators import validator_for
from pydantic import AfterValidator, BaseModel, Field, field_serializer, field_validator, model_validator
from sqlalchemy import BigInteger, Boolean, Index, Integer, String, Text
from sqlalchemy.dialects.mysql import JSON
from sqlalchemy.orm import DeclarativeBase, Mapped, mapped_column


class Base(DeclarativeBase):
    pass


class AgentRow(Base):
    __tablename__ = "t_agent"
    __table_args__ = (Index("ix_agent_prompt_id_agent_id", "f_prompt_id", "f_agent_id"),)

    f_agent_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_name: Mapped[str] = mapped_column(String(100), unique=True)
    f_mode: Mapped[str] = mapped_column(String(10))
    f_prompt_id: Mapped[Optional[str]] = mapped_column(String(50), nullable=True)
    f_prompt_vars_schema: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_model: Mapped[str] = mapped_column(String(100), default="")
    f_tools: Mapped[list] = mapped_column(JSON, default=list)
    f_skills: Mapped[list] = mapped_column(JSON, default=list)
    f_limits: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_status: Mapped[str] = mapped_column(String(20), default="draft")
    f_create_user: Mapped[str] = mapped_column(String(50))
    f_update_user: Mapped[str] = mapped_column(String(50))
    f_create_time: Mapped[int] = mapped_column(BigInteger)
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class PromptRow(Base):
    __tablename__ = "t_agent_prompt"

    f_prompt_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_name: Mapped[str] = mapped_column(String(100), unique=True)
    f_current_version: Mapped[int] = mapped_column(Integer)
    f_update_user: Mapped[str] = mapped_column(String(50))
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class PromptVersionRow(Base):
    __tablename__ = "t_agent_prompt_version"

    f_prompt_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_version: Mapped[int] = mapped_column(Integer, primary_key=True)
    f_content: Mapped[str] = mapped_column(Text)
    f_localized_content: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_source_language: Mapped[str | None] = mapped_column(String(10), nullable=True)
    f_vars_schema: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_create_user: Mapped[str] = mapped_column(String(50))
    f_create_time: Mapped[int] = mapped_column(BigInteger)


class NetworkSettingRow(Base):
    """Per-network additions on top of a shared Agent (public executions only)."""

    __tablename__ = "t_agent_network_setting"

    f_agent_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_kn_id: Mapped[str] = mapped_column(String(128), primary_key=True)
    f_content: Mapped[dict] = mapped_column(JSON)
    f_version: Mapped[int] = mapped_column(Integer, default=1)
    f_update_user: Mapped[str] = mapped_column(String(50))
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class AgentVersionRow(Base):
    """A snapshot of an Agent's configuration; exactly one per Agent is current."""

    __tablename__ = "t_agent_version"

    f_agent_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_version: Mapped[int] = mapped_column(Integer, primary_key=True)
    f_model: Mapped[str] = mapped_column(String(100), default="")
    f_tools: Mapped[list] = mapped_column(JSON, default=list)
    f_limits: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_prompt_version: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)
    f_changes: Mapped[Optional[list]] = mapped_column(JSON, nullable=True)
    f_initial: Mapped[bool] = mapped_column(Boolean, default=False)
    f_current: Mapped[bool] = mapped_column(Boolean, default=False)
    f_deleted: Mapped[bool] = mapped_column(Boolean, default=False)
    f_create_user: Mapped[str] = mapped_column(String(50))
    f_create_time: Mapped[int] = mapped_column(BigInteger)


class UserSettingRow(Base):
    """Per-user additions on top of the shared and network settings."""

    __tablename__ = "t_agent_user_setting"

    f_agent_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_account_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_content: Mapped[dict] = mapped_column(JSON)
    f_version: Mapped[int] = mapped_column(Integer, default=1)
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class PromptOverrideRow(Base):
    __tablename__ = "t_agent_prompt_override"

    f_agent_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_account_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_content: Mapped[str] = mapped_column(Text)
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class ThreadRow(Base):
    __tablename__ = "t_agent_thread"

    f_thread_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_agent_id: Mapped[str] = mapped_column(String(50))
    f_account_id: Mapped[str] = mapped_column(String(50))
    f_create_time: Mapped[int] = mapped_column(BigInteger)
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class TaskRow(Base):
    __tablename__ = "t_agent_task"

    f_task_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_agent_id: Mapped[str] = mapped_column(String(50))
    f_status: Mapped[str] = mapped_column(String(20), default="pending")
    f_input: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_output: Mapped[Optional[str]] = mapped_column(Text, nullable=True)
    f_failure_detail: Mapped[Optional[str]] = mapped_column(Text, nullable=True)
    f_parent_thread_id: Mapped[Optional[str]] = mapped_column(String(50), nullable=True)
    f_account_id: Mapped[str] = mapped_column(String(50))
    f_create_time: Mapped[int] = mapped_column(BigInteger)
    f_update_time: Mapped[int] = mapped_column(BigInteger)
    # What a long run has got to, as its page shows it (a what-if stage): kept
    # apart from the output, which only a finished run has.
    f_progress: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)


# ---- API schemas ----

# Tool references form a discriminated union dispatched on type, validated for
# type and length at the creation boundary. Without that, something like
# {"url":123} would be created successfully and only blow up later, in the MCP
# client, a factory request, or tool registration. extra="allow" preserves extra
# caller fields; once validated everything converts back to dict (see the
# model_validator on AgentSpec), because the execution chain (ref.get in
# tools.py) and the stored JSON column keep consuming dicts. On the way out,
# AgentOut.tools is overridden to a bare dict with no validation, so legacy
# dirty data does not block listing or syncing.


class _ToolRefBase(BaseModel):
    model_config = {"extra": "allow"}
    # Optional display name and description, used by agent-as-tool and as the
    # mcp connection name.
    name: Optional[str] = Field(default=None, max_length=100)
    description: Optional[str] = Field(default=None, max_length=500)


class McpToolRef(_ToolRefBase):
    type: Literal["mcp"]
    url: str = Field(min_length=1, max_length=2048, pattern=r"^https?://")


class ToolboxToolRef(_ToolRefBase):
    type: Literal["toolbox"]
    box_id: str = Field(min_length=1, max_length=100)


class AgentToolRef(_ToolRefBase):
    type: Literal["agent"]
    agent_id: str = Field(min_length=1, max_length=100)


class ContextLoaderToolRef(_ToolRefBase):
    """Context Loader knowledge-network retrieval tools, loaded over its MCP surface.

    Deliberately carries no url: the endpoint comes from CONTEXT_LOADER_MCP_URL,
    so an agent definition can be exported and imported across environments
    without embedding an environment address.
    """

    type: Literal["context_loader"]
    # When undeclared, the existing behaviour of loading every Context Loader
    # business tool is preserved. An agent meant for read-only diagnosis must
    # list the permitted MCP tool names explicitly, so it cannot still receive
    # query or execution-class tools beyond what the prompt constrains.
    allowed_tools: Optional[list[str]] = Field(
        default=None,
        max_length=100,
        description="Allowlist of Context Loader MCP tool names this agent may load; omit it to allow all.",
    )
    # Which Context Loader MCP surface to use: the full tool set or the compact
    # one. Unset keeps the service-wide CONTEXT_LOADER_MCP_URL.
    profile: Optional[Literal["full", "compact"]] = None


class BuiltinToolRef(_ToolRefBase):
    """Tools implemented inside bkn-agent (app/core/builtin_tools.py), built per
    execution from its request context. The provider is registered in code, not
    addressed by url."""

    type: Literal["builtin"]
    provider: str = Field(min_length=1, max_length=100)
    # The provider's tools this Agent mounts; omit it to mount all of them.
    tools: Optional[list[Annotated[str, Field(min_length=1, max_length=128)]]] = Field(
        default=None, max_length=100
    )

    @model_validator(mode="after")
    def _known(self):
        from app.core import builtin_tools

        reason = builtin_tools.unknown_reason(self.model_dump())
        if reason:
            raise ValueError(reason)
        return self


ToolRef = Annotated[
    McpToolRef | ToolboxToolRef | AgentToolRef | ContextLoaderToolRef | BuiltinToolRef,
    Field(discriminator="type"),
]


# Sanity bound for limits.max_output_tokens, in tokens. It only rejects absurd
# values: the real ceiling is the chosen model's context size, which
# mf-model-api enforces per call (400 "max_tokens_limit: <n>k"). Not a storage
# limit; stored values and version snapshots are raw token counts.
MAX_OUTPUT_TOKENS_UPPER_BOUND = 1_000_000


class AgentLimits(BaseModel):
    max_turns: Optional[int] = Field(default=None, ge=1, le=200)
    max_tool_calls: Optional[int] = Field(default=None, ge=0, le=500)
    timeout_s: Optional[int] = Field(default=None, ge=1, le=3600)
    # Output token cap for a single model call. Unset means the provider default,
    # commonly around 4096, which truncates long JSON — raise it for large-input
    # scenarios. It is passed through as the OpenAI-compatible max_tokens and is
    # ultimately bounded by the model's own limit, checked at run time. The
    # lower bound of 10 matches mf-model-api (logics.py max_tokens:
    # conint(ge=10)): accepting 1..9 would
    # let the agent be created while every execution failed downstream with 400.
    max_output_tokens: Optional[int] = Field(
        default=None,
        ge=10,
        le=MAX_OUTPUT_TOKENS_UPPER_BOUND,
        description=(
            "Output cap of one model call, in tokens (10 to 1000000, a sanity "
            "bound). The selected model's own limit applies when the Agent runs; "
            "a value above it fails the run with an upstream max_tokens_limit error."
        ),
    )
    # A task with response_format and no tools normally makes a free-form model
    # call first and then a structured call over that turn. True skips the
    # free-form call: the structured call (native, then prompt fallback) reads
    # the message directly. Ignored when the Agent has tools or the task has no
    # response_format. Unset keeps the two calls.
    single_structured_call: Optional[bool] = Field(
        default=None,
        description=(
            "For a task with response_format and no tools: skip the free-form "
            "model call and answer with the structured call alone. Default false."
        ),
    )
    # Context budget, applied on the public execution surface only. Each tool
    # result sent to the model is capped (schema/discovery tools get their own,
    # wider cap), the most recent results that fit the question's budget are
    # kept, and earlier questions are summarized once the context passes the
    # token threshold. Defaults live in app/core/agent_settings.py.
    keep_tool_results: Optional[int] = Field(
        default=None,
        ge=1,
        le=50,
        description=(
            "Tool results of the current question kept for the model: at least "
            "this many, and more while their capped size fits in "
            "keep_tool_results x data_result_chars, as long as their total stays "
            "under 120000 characters; the latest result is always kept. Default 3."
        ),
    )
    data_result_chars: Optional[int] = Field(
        default=None,
        ge=500,
        le=200000,
        description="Character cap for one data tool result. Default 60000.",
    )
    schema_result_chars: Optional[int] = Field(
        default=None,
        ge=500,
        le=500000,
        description="Character cap for one schema or discovery tool result. Default 120000.",
    )
    summarize_after_tokens: Optional[int] = Field(
        default=None,
        ge=4000,
        le=1000000,
        description=(
            "Earlier questions are summarized once the saved thread passes this "
            "many tokens; the current question is never summarized. Default 60000."
        ),
    )


_ID_PATTERN = r"^[0-9A-Za-z_.-]+$"  # A preset id allows letters, digits, underscore, dot, and hyphen, for stable cross-environment references


class AgentSpec(BaseModel):
    # Optional preset id, given at creation so a module can reference a fixed id
    # across environments; without it the server generates a uuid. An existing id
    # is a creation conflict rather than an overwrite — cross-environment syncing
    # uses the upsert of import. It applies only on creation and is ignored on
    # update.
    agent_id: Optional[str] = Field(default=None, min_length=1, max_length=50, pattern=_ID_PATTERN)
    # Charset: ASCII letters, digits, underscore, or CJK ideographs from the
    # basic block; spaces and hyphens are rejected. The constraint originally
    # aligned with the tool-name validation of the operator-factory toolbox, and
    # since automatic registration was dropped (see "operator factory
    # registration" in the README) it is bkn-agent's own convention. It stays as
    # it is: relaxing it is a behaviour change that needs its own assessment of
    # existing agents and of import/export.
    name: str = Field(min_length=1, max_length=100, pattern=r"^[0-9A-Za-z_一-鿿]+$")
    mode: Literal["chat", "task"] = "chat"
    prompt_id: Optional[str] = None
    prompt_vars_schema: Optional[dict[str, Any]] = None
    model: str = ""
    tools: list[ToolRef] = Field(default_factory=list)
    skills: list[str] = Field(
        default_factory=list,
        description=(
            "Skill mounts. They need the Professional edition: without it, saving or importing "
            "an agent with a non-empty list is refused with 403 BknAgent.Edition.SkillRequired."
        ),
    )
    limits: Optional[AgentLimits] = None
    status: Literal["draft", "published"] = "draft"

    @model_validator(mode="after")
    def _tools_to_dicts(self):
        # Validation (union dispatch plus type and length) already happened
        # during field parsing; this converts everything back to dict, because
        # the execution chain (ref.get) and the stored JSON column know nothing
        # about pydantic models.
        self.tools = [
            t.model_dump(exclude_none=True) if isinstance(t, BaseModel) else t
            for t in self.tools
        ]
        return self

    @field_serializer("tools")
    def _ser_tools(self, v):
        # After _tools_to_dicts the values are dicts, which no longer match the
        # union annotation. An explicit serializer emits them as they are and
        # keeps pydantic from logging PydanticSerializationUnexpectedValue on
        # every serialization.
        return v


class AgentOut(AgentSpec):
    # The read path (DB row -> output object) does not re-validate: if legacy
    # dirty data from before an upgrade failed here, it would take the whole
    # /agents page down with a 500 and make the single-item read unusable for
    # repair. The write model (AgentSpec) validates strictly while the output
    # model passes data through as-is — tools is overridden to a bare dict, and
    # agent_id and name drop their pattern re-validation.
    agent_id: str = Field(min_length=1)
    name: str = Field(min_length=1, max_length=100)
    # list[Any] rather than list[dict]: a scalar element inserted by hand-editing
    # the database is let through too, because listing and the repair path come
    # first; load_tools reports the error at execution time instead.
    tools: list[Any] = Field(default_factory=list)
    create_user: str
    update_user: str
    create_time: int
    update_time: int


class AgentList(BaseModel):
    items: list["AgentOut"]
    total: int
    page: int
    size: int


class AgentDeleted(BaseModel):
    deleted: str


def _check_json_schema(v: Optional[dict[str, Any]]) -> Optional[dict[str, Any]]:
    """Validate response_format as a legal JSON Schema at the request boundary,
    answering 400 outright when it is not. Otherwise an invalid schema travels
    all the way into the structured call, wasting one model call on the native
    path and another on the prompt fallback before the task fails with an error
    that no longer resembles the cause."""
    if v is None:
        return v
    try:
        validator_for(v).check_schema(v)
    except SchemaError as e:
        raise ValueError(f"response_format is not a valid JSON Schema: {e.message}") from e
    except Exception as e:  # Errors from the validator_for stage, such as a malformed $schema field
        raise ValueError(f"response_format is not a valid JSON Schema: {e}") from e
    # The root type must be object: the execution chain assumes the result is a
    # mapping (dict(r) on the native path, extraction between {..} on the
    # fallback path), so an array or scalar root would pass validation and fail
    # at execution. Wrap a list in an object property instead.
    # {"type":"object","properties":{"items":{"type":"array",...}}}。
    if v.get("type") != "object":
        raise ValueError(
            'the root type of response_format must be "type":"object"; '
            'wrap an array or scalar in an object property'
        )
    return v


# Structured output: pass the JSON Schema itself, such as
# {"type":"object","properties":{...}}.
ResponseFormat = Annotated[Optional[dict[str, Any]], AfterValidator(_check_json_schema)]


class ExecutionScope(BaseModel):
    # A field this version does not know (sent by a newer page) is ignored and not
    # stored, so the request runs and its retries still match.
    model_config = {
        "extra": "ignore",
        "json_schema_extra": {
            "oneOf": [
                {"required": ["kn_id"], "properties": {"kn_id": {"type": "string"}, "project_id": {"type": "null"}}},
                {"required": ["project_id"], "properties": {"project_id": {"type": "string"}, **{name: {"type": "null"} for name in ("kn_id", "purpose", "canvas", "workshop_task", "kn_version", "draft_revision")}}},
            ]
        },
    }
    kn_id: Optional[str] = Field(default=None, min_length=1, max_length=128, pattern=_ID_PATTERN)
    project_id: Optional[str] = Field(default=None, min_length=1, max_length=128, pattern=_ID_PATTERN)

    @model_validator(mode="after")
    def _one_scope(self):
        if (self.kn_id is None) == (self.project_id is None):
            raise ValueError("exactly one execution scope is required")
        if self.project_id is not None and any(value is not None for value in (
            self.purpose, self.canvas, self.workshop_task, self.kn_version, self.draft_revision
        )):
            raise ValueError("project scope cannot contain knowledge network options")
        return self

    # Analysis is inference over backend-collected evidence, never a tool runner.
    purpose: Optional[Literal["eval_root_cause"]] = Field(
        default=None,
        description="Root cause analysis for eval_assistant only. Disables all tools and skills; evidence is collected by Eval before execution.",
    )
    # The graph explorer's canvas: snapshot, selection, canvas_id and revision.
    # Read by an Agent that mounts the graph_explorer builtin provider, as an empty
    # canvas when absent or not valid; other Agents ignore it.
    canvas: Optional[dict[str, Any]] = None
    # The Workshop task the run analyses: its app and task. Read by an Agent that
    # mounts the Enterprise edition's workshop_task builtin provider, as no task
    # when absent or not valid; other Agents ignore it. Unset, it stays out of the
    # run's record, so a thread begun without it goes on as before.
    workshop_task: Optional[dict[str, Any]] = None

    @field_validator("canvas", "workshop_task", mode="before")
    @classmethod
    def _object_or_none(cls, value: Any) -> Any:
        """A canvas or task that is not an object is read as absent rather than refused."""
        return value if isinstance(value, dict) else None

    # Which definitions of the network the run reads. Both are sent to Context
    # Loader as headers and pinned into every scoped tool call like kn_id.
    kn_version: Optional[str] = Field(
        default=None,
        pattern=r"^(running|draft|[1-9][0-9]{0,9})$",
        description=(
            "Version of the knowledge network the run reads: running, draft, or a"
            " version number. Without it the network's default read applies."
        ),
    )
    draft_revision: Optional[int] = Field(
        default=None,
        ge=0,
        description=(
            "Draft revision the run must read. Without kn_version the run reads the"
            " draft; with a kn_version other than draft it is ignored. A read after"
            " the draft moved on fails instead of mixing revisions."
        ),
    )


class ExecutionRequest(BaseModel):
    model_config = {"extra": "forbid"}
    agent_id: str = Field(min_length=1, max_length=50, pattern=_ID_PATTERN)
    message: str = Field(min_length=1, max_length=100000)
    client_request_id: str = Field(min_length=1, max_length=100, pattern=_ID_PATTERN)
    thread_id: Optional[str] = Field(
        default=None, min_length=1, max_length=50, pattern=_ID_PATTERN
    )
    model_id: Optional[str] = Field(
        default=None,
        min_length=1,
        max_length=100,
        pattern=_ID_PATTERN,
        description=(
            "Optional chat (llm) model the caller can use; without it the Agent's"
            " own model answers. A model the caller cannot use, or that is not a"
            " chat model, is rejected before the run starts. Fixed for the thread:"
            " a later turn with a different or missing model_id returns 409."
        ),
    )
    context: ExecutionScope
    turn_context: Optional[dict[str, Any]] = None


class AgentSetting(BaseModel):
    """A network or user layer: appends instructions and narrows tools and limits.

    It can never widen what the layer above allows; values beyond it are clamped
    when the layers are merged.
    """

    model_config = {"extra": "forbid"}
    instruction: Optional[str] = Field(default=None, max_length=2000)
    allowed_tools: Optional[
        list[Annotated[str, Field(min_length=1, max_length=128)]]
    ] = Field(default=None, max_length=100)
    limits: Optional[AgentLimits] = None


class AgentSettingOut(BaseModel):
    agent_id: str
    setting: AgentSetting
    # 0 means no setting has been saved for this layer.
    version: int
    update_time: Optional[int] = None


class SharedAgentUpdate(BaseModel):
    """Shared runtime fields an administrator may change from Studio."""

    model_config = {"extra": "forbid"}
    # Empty string means the platform default model.
    model: Optional[str] = Field(default=None, max_length=200)
    limits: Optional[AgentLimits] = None
    status: Optional[Literal["draft", "published"]] = None
    # Context Loader MCP surface for this Agent; null restores the service default.
    mcp_profile: Optional[Literal["full", "compact"]] = None


class ExecutionOut(BaseModel):
    run_id: str
    agent_id: str
    thread_id: str
    status: Literal["pending", "running", "paused", "succeeded", "failed", "cancelled"]
    result: Optional[dict[str, Any]] = None
    error: Optional[dict[str, Any]] = None


class ChatRequest(BaseModel):
    agent_id: str
    thread_id: Optional[str] = None
    message: str = Field(min_length=1)
    skills: list[str] = Field(default_factory=list)
    prompt_override: Optional[str] = None
    prompt_vars: dict[str, Any] = Field(default_factory=dict)
    # Structured output: once the tool loop finishes, one more structured call
    # runs and its result is returned through the SSE `structured` event, while
    # body tokens keep streaming as usual. It depends on support in the
    # underlying model (with_structured_output / function calling) and degrades
    # to the prompt path when that is missing; see core/structured.py.
    response_format: ResponseFormat = None


class InvokeRequest(BaseModel):
    """Synchronous one-shot execution; agent_id is taken from the path."""

    message: str = Field(min_length=1)
    agent_version: Optional[int] = Field(
        default=None, ge=1, le=2147483647, strict=True,
        description="Run this existing agent version; omitted uses the current configuration.",
    )
    skills: list[str] = Field(default_factory=list)
    prompt_override: Optional[str] = None
    prompt_vars: dict[str, Any] = Field(default_factory=dict)
    # Structured output: the task output stores the serialized JSON; see
    # ChatRequest.response_format.
    response_format: ResponseFormat = None
    track_model_requests: bool = Field(
        default=False,
        description="Record individual model request usage. Disables automatic model client retries "
                    "so every HTTP attempt can be associated with a distinct receipt; transient model "
                    "errors can fail the task and may require a caller-managed retry.",
    )


class TaskVersionOut(BaseModel):
    agent_id: str
    agent_version: int = Field(ge=1)
    prompt_version: Optional[int] = Field(default=None, ge=1)
    tool_free: bool


class TaskModelBudget(BaseModel):
    agent_version: int = Field(ge=1)
    model_id: str = Field(min_length=1)
    model_name: str = Field(min_length=1)
    context_tokens: int = Field(ge=1)
    max_output_tokens: int = Field(ge=1)
    timeout_s: int = Field(ge=1)


class PlannedTaskModel(BaseModel):
    model_id: str = Field(min_length=1, max_length=200)
    context_tokens: int = Field(ge=1, strict=True)
    max_output_tokens: int = Field(ge=1, strict=True)


class RunRequest(BaseModel):
    agent_id: str
    agent_version: Optional[int] = Field(
        default=None, ge=1, le=2147483647, strict=True,
        description="Run this existing agent version; omitted uses the current configuration.",
    )
    planned_model: Optional[PlannedTaskModel] = None
    message: str = Field(min_length=1)
    skills: list[str] = Field(default_factory=list)
    prompt_override: Optional[str] = None
    prompt_vars: dict[str, Any] = Field(default_factory=dict)
    # Structured output: the task output stores the serialized JSON; see
    # ChatRequest.response_format.
    response_format: ResponseFormat = None
    track_model_requests: bool = Field(
        default=False,
        description="Record individual model request usage. Disables automatic model client retries "
                    "so every HTTP attempt can be associated with a distinct receipt; transient model "
                    "errors can fail the task and may require a caller-managed retry.",
    )


class PromptSpec(BaseModel):
    # Optional preset id, as in AgentSpec.agent_id: without it the server
    # generates a uuid, and a collision is an error.
    prompt_id: Optional[str] = Field(default=None, min_length=1, max_length=50, pattern=_ID_PATTERN)
    name: str = Field(min_length=1, max_length=100)
    content: str = Field(min_length=1)
    vars_schema: Optional[dict[str, Any]] = None


class PromptPublish(BaseModel):
    content: str = Field(min_length=1)
    vars_schema: Optional[dict[str, Any]] = None


# Match Studio trim whitespace; consume the whole value for generated clients.
_SHARED_PROMPT_CONTENT_PATTERN = (
    r"^[\s\S]*[^\u0009-\u000d\u0020\u00a0\u1680\u2000-\u200a"
    r"\u2028\u2029\u202f\u205f\u3000\ufeff][\s\S]*$"
)


class SharedPromptPublish(PromptPublish):
    # Older callers may omit this; unknown is explicit, never language detection.
    source_language: Literal["zh-CN", "en-US"] | None = None
    content: str = Field(
        min_length=1,
        pattern=_SHARED_PROMPT_CONTENT_PATTERN,
        description="Must contain a character outside ECMAScript trim whitespace; original formatting is preserved.",
    )


class PromptVersionPublish(SharedPromptPublish):
    version: int = Field(ge=1, le=2147483647, strict=True)


class PromptTranslationPut(BaseModel):
    content: str = Field(min_length=1, pattern=_SHARED_PROMPT_CONTENT_PATTERN)
    source_language: Literal["zh-CN", "en-US"]
    source_content_sha256: str = Field(pattern=r"^[0-9a-f]{64}$")


class PromptRollback(BaseModel):
    version: int = Field(ge=1)


class PromptOut(BaseModel):
    prompt_id: str
    name: str
    current_version: int
    content: str
    vars_schema: Optional[dict] = None
    update_user: str
    update_time: int


class PromptVersionOut(BaseModel):
    version: int
    content: str
    vars_schema: Optional[dict] = None
    create_user: str
    create_time: int


class PromptList(BaseModel):
    items: list["PromptOut"]
    total: int
    page: int
    size: int


class PromptVersionList(BaseModel):
    items: list["PromptVersionOut"]


class OverridePut(BaseModel):
    content: str = Field(min_length=1)


class OverrideState(BaseModel):
    agent_id: str
    account_id: str
    source: Literal["override"]


class OverrideDeleted(BaseModel):
    deleted: bool
    fallback: Literal["default"]


class ErrorEnvelope(BaseModel):
    """Platform error envelope, used by every non-2xx response."""

    code: str
    description: str
    detail: str
    solution: str
    trace_id: str
    link: str = ""


class EffectivePromptOut(BaseModel):
    source: Literal["override", "default"]
    content: str
    prompt_id: Optional[str] = None
    version: Optional[int] = None


class ThreadMessage(BaseModel):
    role: Literal["user", "assistant", "tool"]
    content: str
    tool_calls: list[str] = Field(default_factory=list)
    tool_call_ids: list[str] = Field(
        default_factory=list,
        description="The ids of `tool_calls`, in their order; on a tool message, the one call it answers.",
    )
    is_error: bool = Field(default=False, description="On a tool message: the call failed or was turned down.")
    run_id: Optional[str] = Field(
        default=None, description="On a user message: the run it started, when that was kept."
    )
    files: list[str] = Field(default_factory=list, description="On a user message: the names of the attached files.")


class ThreadOut(BaseModel):
    thread_id: str
    agent_id: str
    create_time: int
    update_time: int
    messages: list[ThreadMessage]


class ModelRequestReceipt(BaseModel):
    client_request_id: str
    gateway_request_id: Optional[str] = None
    model_id: Optional[str] = None
    started_at: int
    finished_at: Optional[int] = None
    status: Literal["running", "succeeded", "failed", "cancelled"]
    http_status: Optional[int] = None
    input_tokens: Optional[int] = None
    output_tokens: Optional[int] = None
    metering_state: Optional[Literal["confirmed", "unconfirmed"]] = None
    metering_records: Optional[list[dict]] = None


class TaskOut(BaseModel):
    task_id: str
    agent_id: str
    agent_version: Optional[int] = None
    prompt_version: Optional[int] = None
    model: Optional[str] = None
    model_id: Optional[str] = None
    # Tokens of the model calls that reported usage, agent-as-tool calls
    # included; unmetered_calls counts those that did not. All None on tasks
    # from before usage was recorded.
    input_tokens: Optional[int] = None
    output_tokens: Optional[int] = None
    model_calls: Optional[int] = None
    unmetered_calls: Optional[int] = None
    model_requests: Optional[list[ModelRequestReceipt]] = None
    # paused: an assistant run that waits for its user.
    status: Literal["pending", "running", "paused", "succeeded", "failed"]
    input: Optional[dict] = None
    output: Optional[str] = None
    failure_detail: Optional[str] = None
    parent_thread_id: Optional[str] = None
    create_time: int
    update_time: int


# ---------- Import and export (impex) ----------


class PromptExport(BaseModel):
    prompt_id: str
    name: str
    content: str
    vars_schema: Optional[dict[str, Any]] = None


class AgentExportItem(BaseModel):
    agent_id: str
    spec: AgentSpec
    prompt: Optional[PromptExport] = None  # The currently effective version; the import side publishes a new one when the content changed


class ExportRequest(BaseModel):
    agent_ids: list[str] = Field(min_length=1)


class ExportPackage(BaseModel):
    format: Literal["bkn-agent/v1"] = "bkn-agent/v1"
    exported_at: int
    items: list[AgentExportItem]


class ImportRequest(BaseModel):
    package: ExportPackage


class ImportItemResult(BaseModel):
    agent_id: str
    name: str
    action: Literal["created", "updated", "failed"]
    prompt_action: Literal["created", "version_published", "unchanged", "none"] = "none"
    error: Optional[str] = None


class ImportResult(BaseModel):
    results: list[ImportItemResult]
    warnings: list[str] = Field(default_factory=list)
