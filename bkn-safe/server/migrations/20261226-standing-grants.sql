-- Copyright openbkn.ai
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

-- Back up bkn-safe before applying this additive schema. Apply after
-- 20261120-execution-grants.sql. bkn-safe also creates the table and the column
-- at startup; applying this by hand first is safe and idempotent. No existing
-- identity, credential or grant is changed.
USE safe;

CREATE TABLE IF NOT EXISTS standing_grants (
    id varchar(64) PRIMARY KEY,
    delegator_id varchar(64),
    kn_id varchar(128),
    agent_id varchar(128),
    purpose_id varchar(128),
    expires_at datetime(3),
    status varchar(16) NOT NULL,
    created_at datetime(3),
    updated_at datetime(3)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- MySQL has no ADD COLUMN IF NOT EXISTS.
SET @add_column = (SELECT IF(COUNT(*) = 0,
    'ALTER TABLE execution_grants ADD COLUMN standing_grant_id varchar(64)', 'SELECT 1')
    FROM information_schema.columns
    WHERE table_schema = 'safe' AND table_name = 'execution_grants' AND column_name = 'standing_grant_id');
PREPARE add_column FROM @add_column;
EXECUTE add_column;
DEALLOCATE PREPARE add_column;
