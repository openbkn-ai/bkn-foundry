-- Copyright openbkn.ai
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

-- An action that runs a Cypher statement keeps the statement in its action source, which
-- does not fit into 255 characters.

USE openbkn;

ALTER TABLE t_action_type
  MODIFY COLUMN f_action_source TEXT NOT NULL COMMENT '行动资源';
