-- Copyright openbkn.ai
--
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

USE openbkn;

-- 知识网络级开关：Context Loader（MCP）的精确实例查询是否跳过本地索引、直连源库
ALTER TABLE t_knowledge_network
  ADD COLUMN IF NOT EXISTS f_mcp_ignore_local_index TINYINT NOT NULL DEFAULT 0 COMMENT 'MCP 精确实例查询是否跳过本地索引' AFTER f_skill_content;
