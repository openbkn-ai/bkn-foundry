-- Copyright (c) 2026 OpenBKN
-- SPDX-License-Identifier: LicenseRef-OpenBKN
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt.

-- The per-interaction table continues to drive current policy eligibility.
-- Keep a separate immutable row for each run that retained the interaction.
CREATE TABLE IF NOT EXISTS bkn_trace_archive_retained_history (
    interaction_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    run_id VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    policy_version VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    stage VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    measured BIGINT NOT NULL,
    measured_at_least TINYINT(1) NOT NULL DEFAULT 0,
    budget BIGINT NOT NULL,
    unit VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    retained_at DATETIME(6) NOT NULL,
    PRIMARY KEY (run_id, interaction_id),
    INDEX idx_bkn_trace_retained_history_order (run_id, retained_at, interaction_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

INSERT INTO bkn_trace_archive_retained_history
    (interaction_id, run_id, policy_version, stage, measured, measured_at_least, budget, unit, retained_at)
SELECT interaction_id, run_id, policy_version, stage, measured, measured_at_least, budget, unit, retained_at
FROM bkn_trace_archive_retained
ON DUPLICATE KEY UPDATE interaction_id=VALUES(interaction_id);
