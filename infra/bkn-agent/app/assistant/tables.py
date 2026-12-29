# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Rows of the assistant's tables (migrations/bkn-agent 0.3.1/01-global-assistant.sql)."""

from typing import Optional

from sqlalchemy import BigInteger, Index, Integer, String
from sqlalchemy.dialects.mysql import JSON
from sqlalchemy.orm import Mapped, mapped_column

from app.models import Base


class ApprovalRow(Base):
    """One card: the steps a run stopped at, what the user decided and what came of each."""

    __tablename__ = "t_agent_assistant_approval"
    __table_args__ = (
        Index("idx_approval_account", "f_account_id", "f_status", "f_expire_time"),
        Index("idx_approval_thread", "f_thread_id"),
        Index("idx_approval_task", "f_task_id"),
    )

    f_approval_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_account_id: Mapped[str] = mapped_column(String(50))
    f_account_type: Mapped[str] = mapped_column(String(20))
    # chat, or background for a run nobody watches
    f_run_kind: Mapped[str] = mapped_column(String(20), default="chat")
    # The checkpointer's thread: the conversation, or a background run's task.
    f_thread_id: Mapped[str] = mapped_column(String(50))
    f_run_id: Mapped[str] = mapped_column(String(50))
    f_task_id: Mapped[Optional[str]] = mapped_column(String(50), nullable=True)
    f_items: Mapped[list] = mapped_column(JSON)
    # pending, decided, expired or superseded
    f_status: Mapped[str] = mapped_column(String(20))
    f_decisions: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_decided_by: Mapped[Optional[str]] = mapped_column(String(50), nullable=True)
    f_expire_time: Mapped[int] = mapped_column(BigInteger)
    f_decided_time: Mapped[Optional[int]] = mapped_column(BigInteger, nullable=True)
    f_create_time: Mapped[int] = mapped_column(BigInteger)
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class MemoryRow(Base):
    __tablename__ = "t_agent_user_memory"
    __table_args__ = (Index("idx_memory_scope", "f_account_id", "f_scope_type", "f_scope_id"),)

    f_memory_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_account_id: Mapped[str] = mapped_column(String(50))
    f_account_type: Mapped[str] = mapped_column(String(20))
    f_kind: Mapped[str] = mapped_column(String(30))
    f_scope_type: Mapped[str] = mapped_column(String(20), default="global")
    f_scope_id: Mapped[str] = mapped_column(String(128), default="")
    f_content: Mapped[str] = mapped_column(String(200))
    f_source: Mapped[str] = mapped_column(String(20))
    # The settings row keeps its fields here.
    f_attrs: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_thread_id: Mapped[Optional[str]] = mapped_column(String(50), nullable=True)
    f_last_used_time: Mapped[Optional[int]] = mapped_column(BigInteger, nullable=True)
    f_create_time: Mapped[int] = mapped_column(BigInteger)
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class AssistantThreadRow(Base):
    __tablename__ = "t_agent_assistant_thread"
    __table_args__ = (Index("idx_assistant_thread_account", "f_account_id", "f_last_active_time"),)

    f_thread_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_account_id: Mapped[str] = mapped_column(String(50))
    f_account_type: Mapped[str] = mapped_column(String(20))
    f_title: Mapped[str] = mapped_column(String(100))
    f_turns: Mapped[int] = mapped_column(Integer, default=0)
    # The user messages memories were already taken from.
    f_extracted_turn: Mapped[int] = mapped_column(Integer, default=0)
    f_input_tokens: Mapped[int] = mapped_column(BigInteger, default=0)
    f_cached_tokens: Mapped[int] = mapped_column(BigInteger, default=0)
    f_output_tokens: Mapped[int] = mapped_column(BigInteger, default=0)
    f_last_active_time: Mapped[int] = mapped_column(BigInteger)
    f_create_time: Mapped[int] = mapped_column(BigInteger)
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class UsageDailyRow(Base):
    __tablename__ = "t_agent_assistant_usage_daily"

    f_account_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_day: Mapped[str] = mapped_column(String(10), primary_key=True)
    f_source: Mapped[str] = mapped_column(String(20), primary_key=True)
    f_model_id: Mapped[str] = mapped_column(String(100), primary_key=True)
    f_input_tokens: Mapped[int] = mapped_column(BigInteger, default=0)
    f_cached_tokens: Mapped[int] = mapped_column(BigInteger, default=0)
    f_output_tokens: Mapped[int] = mapped_column(BigInteger, default=0)
    f_calls: Mapped[int] = mapped_column(Integer, default=0)
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class QuotaRow(Base):
    """A daily token limit an administrator set: one user's, or everybody's in the row without an account."""

    __tablename__ = "t_agent_assistant_quota"

    f_account_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_daily_tokens: Mapped[int] = mapped_column(BigInteger)
    f_update_user: Mapped[str] = mapped_column(String(50))
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class AssistantTaskRow(Base):
    """One piece of work: a build elsewhere, or a background run of an Agent."""

    __tablename__ = "t_agent_assistant_task"
    __table_args__ = (
        Index("idx_assistant_task_account", "f_account_id", "f_account_type", "f_status", "f_update_time"),
        Index("idx_assistant_task_group", "f_group_id"),
        Index("idx_assistant_task_schedule", "f_schedule_id"),
        Index("idx_assistant_task_status", "f_status", "f_update_time"),
    )

    f_task_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_account_id: Mapped[str] = mapped_column(String(50))
    f_account_type: Mapped[str] = mapped_column(String(20))
    f_type: Mapped[str] = mapped_column(String(64))
    f_payload_version: Mapped[int] = mapped_column(Integer, default=1)
    f_title: Mapped[str] = mapped_column(String(200))
    f_status: Mapped[str] = mapped_column(String(20))
    f_reason: Mapped[Optional[str]] = mapped_column(String(20), nullable=True)
    f_detail: Mapped[Optional[str]] = mapped_column(String(500), nullable=True)
    f_group_id: Mapped[Optional[str]] = mapped_column(String(50), nullable=True)
    f_schedule_id: Mapped[Optional[str]] = mapped_column(String(50), nullable=True)
    f_origin: Mapped[str] = mapped_column(String(20))
    f_summary: Mapped[Optional[str]] = mapped_column(String(1000), nullable=True)
    f_payload: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_result: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_external_ref: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_waiting: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_changed_resources: Mapped[Optional[list]] = mapped_column(JSON, nullable=True)
    f_link: Mapped[Optional[str]] = mapped_column(String(1024), nullable=True)
    f_thread_id: Mapped[Optional[str]] = mapped_column(String(50), nullable=True)
    f_input_tokens: Mapped[int] = mapped_column(BigInteger, default=0)
    f_cached_tokens: Mapped[int] = mapped_column(BigInteger, default=0)
    f_output_tokens: Mapped[int] = mapped_column(BigInteger, default=0)
    f_checked_time: Mapped[Optional[int]] = mapped_column(BigInteger, nullable=True)
    f_start_time: Mapped[Optional[int]] = mapped_column(BigInteger, nullable=True)
    f_finish_time: Mapped[Optional[int]] = mapped_column(BigInteger, nullable=True)
    f_create_time: Mapped[int] = mapped_column(BigInteger)
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class ScheduleRow(Base):
    __tablename__ = "t_agent_assistant_schedule"
    __table_args__ = (
        Index("idx_assistant_schedule_account", "f_account_id", "f_account_type", "f_update_time"),
        Index("idx_assistant_schedule_due", "f_status", "f_next_run_time"),
    )

    f_schedule_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_account_id: Mapped[str] = mapped_column(String(50))
    f_account_type: Mapped[str] = mapped_column(String(20))
    f_title: Mapped[str] = mapped_column(String(200))
    # reminder, digest, subagent or kn_optimize
    f_kind: Mapped[str] = mapped_column(String(20))
    f_payload: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    # time, event or goal
    f_trigger: Mapped[str] = mapped_column(String(10))
    f_condition: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_cursor: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    f_cron: Mapped[Optional[str]] = mapped_column(String(100), nullable=True)
    f_run_at: Mapped[Optional[int]] = mapped_column(BigInteger, nullable=True)
    f_timezone: Mapped[str] = mapped_column(String(64), default="UTC")
    # active, paused, finished, expired or deleted
    f_status: Mapped[str] = mapped_column(String(20))
    f_notify_policy: Mapped[str] = mapped_column(String(20), default="always")
    f_next_run_time: Mapped[Optional[int]] = mapped_column(BigInteger, nullable=True)
    f_last_run_time: Mapped[Optional[int]] = mapped_column(BigInteger, nullable=True)
    f_failure_count: Mapped[int] = mapped_column(Integer, default=0)
    f_grant_id: Mapped[Optional[str]] = mapped_column(String(50), nullable=True)
    f_expire_time: Mapped[Optional[int]] = mapped_column(BigInteger, nullable=True)
    f_thread_id: Mapped[Optional[str]] = mapped_column(String(50), nullable=True)
    f_create_time: Mapped[int] = mapped_column(BigInteger)
    f_update_time: Mapped[int] = mapped_column(BigInteger)


class MessageRow(Base):
    """A message one user sent to others through the assistant."""

    __tablename__ = "t_agent_assistant_message"
    __table_args__ = (Index("idx_assistant_message_sender", "f_sender_id", "f_create_time"),)

    f_message_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_sender_id: Mapped[str] = mapped_column(String(50))
    f_body: Mapped[str] = mapped_column(String(1000))
    f_links: Mapped[Optional[list]] = mapped_column(JSON, nullable=True)
    f_thread_id: Mapped[Optional[str]] = mapped_column(String(50), nullable=True)
    f_create_time: Mapped[int] = mapped_column(BigInteger)


class MessageRecipientRow(Base):
    __tablename__ = "t_agent_assistant_message_recipient"
    __table_args__ = (Index("idx_assistant_recipient_inbox", "f_recipient_id", "f_message_id"),)

    f_message_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_recipient_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_read_time: Mapped[Optional[int]] = mapped_column(BigInteger, nullable=True)


class FeedbackRow(Base):
    """An answer its user marked as right or wrong. The answer itself is not copied."""

    __tablename__ = "t_agent_assistant_feedback"
    __table_args__ = (
        Index("uk_assistant_feedback_run", "f_account_id", "f_run_id", unique=True),
        Index("idx_assistant_feedback_kn", "f_kn_id", "f_create_time"),
    )

    f_feedback_id: Mapped[str] = mapped_column(String(50), primary_key=True)
    f_account_id: Mapped[str] = mapped_column(String(50))
    f_run_id: Mapped[str] = mapped_column(String(50))
    f_kn_id: Mapped[str] = mapped_column(String(128), default="")
    f_rating: Mapped[str] = mapped_column(String(20))
    f_comment: Mapped[Optional[str]] = mapped_column(String(500), nullable=True)
    f_create_time: Mapped[int] = mapped_column(BigInteger)
