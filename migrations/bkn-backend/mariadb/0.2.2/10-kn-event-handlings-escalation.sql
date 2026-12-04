-- Copyright openbkn.ai
--
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

-- An event class may handle its events with several action types, each at most once, and may
-- escalate an event still open some hours after it opened.

USE openbkn;

-- 一个事件可以有多条自动处置，每条一个行动类。存量每个事件至多一行，改主键不会冲突；
-- 再次执行只是重建同一个主键。
ALTER TABLE t_kn_event_handling DROP PRIMARY KEY, ADD PRIMARY KEY (f_event_id, f_action_type_id);

-- 知识网络事件的升级：事件类配置了升级时，事件开启时一行，到期时仍未结束则修改严重程度并执行升级行动
CREATE TABLE IF NOT EXISTS t_kn_event_escalation (
  f_event_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '事件ID',
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_event_type VARCHAR(64) NOT NULL DEFAULT '' COMMENT '事件类ID',
  f_opened_at BIGINT(20) NOT NULL DEFAULT 0 COMMENT '计时起点：规则事件为首次发现时间，登记事件为记录时间',
  f_due_at BIGINT(20) NOT NULL DEFAULT 0 COMMENT '到期时间',
  f_status VARCHAR(16) NOT NULL DEFAULT '' COMMENT 'queued 等待|escalated 已升级|not_needed 无需升级|cancelled 已取消|needs_person 需人工发起|failed 未能执行',
  f_escalated_at BIGINT(20) NOT NULL DEFAULT 0 COMMENT '修改严重程度并记录升级的时间，0 为尚未升级',
  f_action_type_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '升级行动类ID，空为不执行行动',
  f_target TEXT NOT NULL COMMENT '升级行动的对象：事件关于的对象的标识，JSON',
  f_parameters TEXT NOT NULL COMMENT '升级行动输入的取值：{参数名: {value_from, value}}，JSON',
  f_subject_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '执行身份ID，即识别的执行身份',
  f_subject_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '执行身份类型',
  f_attempts INT NOT NULL DEFAULT 0 COMMENT '升级行动已尝试次数',
  f_next_at BIGINT(20) NOT NULL DEFAULT 0 COMMENT '下次处理时间：到期时间，或升级行动的下次尝试时间',
  f_execution_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '行动执行ID',
  f_message VARCHAR(1000) NOT NULL DEFAULT '' COMMENT '无需升级、已取消、未能执行或需人工发起的原因',
  f_create_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '创建时间',
  f_update_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '更新时间',
  PRIMARY KEY (f_event_id),
  INDEX idx_kn_event_escalation_due (f_status, f_next_at),
  INDEX idx_kn_event_escalation_kn (f_kn_id, f_event_type)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '知识网络事件的升级';
