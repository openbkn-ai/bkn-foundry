-- Copyright openbkn.ai
--
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

USE openbkn;

CREATE TABLE IF NOT EXISTS t_action_schedule_run (
  f_schedule_id VARCHAR(40) NOT NULL,
  f_due_at BIGINT NOT NULL,
  f_snapshot MEDIUMTEXT NOT NULL,
  f_status VARCHAR(16) NOT NULL DEFAULT 'queued',
  f_next_at BIGINT NOT NULL,
  f_fence VARCHAR(36) NOT NULL DEFAULT '',
  f_execution_id VARCHAR(40) NOT NULL DEFAULT '',
  f_governance_request_id VARCHAR(128) NOT NULL DEFAULT '',
  f_reason VARCHAR(1000) NOT NULL DEFAULT '',
  PRIMARY KEY (f_schedule_id, f_due_at),
  KEY idx_action_schedule_run_due (f_status, f_next_at),
  CONSTRAINT fk_action_schedule_run_schedule FOREIGN KEY (f_schedule_id)
    REFERENCES t_action_schedule (f_id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin
  COMMENT = 'Durable scheduled action triggers and governance continuation';

ALTER TABLE t_kn_event_handling
  ADD COLUMN IF NOT EXISTS f_governance_request_id VARCHAR(128) NOT NULL DEFAULT '' AFTER f_next_at;
