-- Copyright openbkn.ai
--
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

USE openbkn;

-- 业务规则：知识网络级的自然语言规则，不随版本分支，保存即生效
CREATE TABLE IF NOT EXISTS t_bkn_business_rule (
  f_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '规则ID',
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_no INT NOT NULL DEFAULT 0 COMMENT '网络内编号，显示为 R-001，删除后不复用',
  f_title VARCHAR(255) NOT NULL DEFAULT '' COMMENT '标题',
  f_title_by_ai TINYINT NOT NULL DEFAULT 0 COMMENT '标题是否由 AI 生成',
  f_text MEDIUMTEXT NOT NULL COMMENT '正文',
  f_source VARCHAR(512) NOT NULL DEFAULT '' COMMENT '来源',
  f_effective_date VARCHAR(10) NOT NULL DEFAULT '' COMMENT '生效日期 YYYY-MM-DD，空为长期有效',
  f_enabled TINYINT NOT NULL DEFAULT 1 COMMENT '是否启用',
  f_deleted TINYINT NOT NULL DEFAULT 0 COMMENT '是否已删除，删除只做标记',
  f_revision INT NOT NULL DEFAULT 1 COMMENT '当前修订号',
  f_embedding MEDIUMBLOB DEFAULT NULL COMMENT '标题与正文的向量，float32 小端',
  f_embedding_model VARCHAR(128) NOT NULL DEFAULT '' COMMENT '生成向量所用模型',
  f_embed_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '向量生成时间',
  f_creator VARCHAR(40) NOT NULL DEFAULT '' COMMENT '创建者ID',
  f_creator_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '创建者类型',
  f_create_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '创建时间',
  f_updater VARCHAR(40) NOT NULL DEFAULT '' COMMENT '更新者ID',
  f_updater_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '更新者类型',
  f_update_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '更新时间',
  PRIMARY KEY (f_id),
  UNIQUE KEY uk_bkn_business_rule_no (f_kn_id, f_no)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '业务规则';

-- 业务规则与对象类、行动类的关联
CREATE TABLE IF NOT EXISTS t_bkn_business_rule_link (
  f_rule_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '规则ID',
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_target_kind VARCHAR(16) NOT NULL DEFAULT '' COMMENT 'object_type|action_type',
  f_target_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '对象类或行动类ID',
  f_target_name VARCHAR(255) NOT NULL DEFAULT '' COMMENT '关联时的名称',
  f_creator VARCHAR(40) NOT NULL DEFAULT '' COMMENT '关联者ID',
  f_creator_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '关联者类型',
  f_create_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '关联时间',
  PRIMARY KEY (f_rule_id, f_target_kind, f_target_id),
  INDEX idx_bkn_business_rule_link_target (f_kn_id, f_target_kind, f_target_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '业务规则关联';

-- 业务规则修订记录：每次修改一行，内容为修改后的完整快照
CREATE TABLE IF NOT EXISTS t_bkn_business_rule_revision (
  f_rule_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '规则ID',
  f_revision INT NOT NULL DEFAULT 0 COMMENT '修订号',
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_op VARCHAR(16) NOT NULL DEFAULT '' COMMENT 'create|update|link|unlink|restore|delete',
  f_title VARCHAR(255) NOT NULL DEFAULT '' COMMENT '标题',
  f_text MEDIUMTEXT NOT NULL COMMENT '正文',
  f_source VARCHAR(512) NOT NULL DEFAULT '' COMMENT '来源',
  f_effective_date VARCHAR(10) NOT NULL DEFAULT '' COMMENT '生效日期',
  f_enabled TINYINT NOT NULL DEFAULT 1 COMMENT '是否启用',
  f_links MEDIUMTEXT NOT NULL COMMENT '关联列表JSON',
  f_updater VARCHAR(40) NOT NULL DEFAULT '' COMMENT '修改者ID',
  f_updater_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '修改者类型',
  f_update_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '修改时间',
  PRIMARY KEY (f_rule_id, f_revision)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '业务规则修订记录';

-- 业务术语：一行一条术语，网络内术语名唯一
CREATE TABLE IF NOT EXISTS t_bkn_business_term (
  f_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '术语ID',
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_term VARCHAR(64) NOT NULL DEFAULT '' COMMENT '术语名',
  f_norm VARCHAR(64) NOT NULL DEFAULT '' COMMENT '统一大小写、全半角与空白后的术语名',
  f_definition TEXT NOT NULL COMMENT '释义',
  f_category VARCHAR(64) NOT NULL DEFAULT '' COMMENT '分类',
  f_source VARCHAR(512) NOT NULL DEFAULT '' COMMENT '来源',
  f_status VARCHAR(16) NOT NULL DEFAULT '' COMMENT 'candidate|active|disabled',
  f_origin VARCHAR(16) NOT NULL DEFAULT '' COMMENT 'manual|import|ai|project',
  f_import_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '导入编号',
  f_creator VARCHAR(40) NOT NULL DEFAULT '' COMMENT '创建者ID',
  f_creator_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '创建者类型',
  f_create_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '创建时间',
  f_updater VARCHAR(40) NOT NULL DEFAULT '' COMMENT '更新者ID',
  f_updater_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '更新者类型',
  f_update_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '更新时间',
  PRIMARY KEY (f_id),
  UNIQUE KEY uk_bkn_business_term_norm (f_kn_id, f_norm)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '业务术语';

-- 业务术语的其他写法：同一写法可属于多条术语
CREATE TABLE IF NOT EXISTS t_bkn_business_term_spelling (
  f_term_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '术语ID',
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_text VARCHAR(64) NOT NULL DEFAULT '' COMMENT '写法',
  f_norm VARCHAR(64) NOT NULL DEFAULT '' COMMENT '统一大小写、全半角与空白后的写法',
  f_kind VARCHAR(16) NOT NULL DEFAULT '' COMMENT 'english|abbreviation|alias',
  PRIMARY KEY (f_term_id, f_norm),
  INDEX idx_bkn_business_term_spelling_norm (f_kn_id, f_norm)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '业务术语的其他写法';

-- 业务术语修改记录
CREATE TABLE IF NOT EXISTS t_bkn_business_term_change (
  f_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '记录ID',
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_term_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '术语ID，导入时为空',
  f_op VARCHAR(16) NOT NULL DEFAULT '' COMMENT 'create|update|confirm|disable|enable|delete|import',
  f_detail MEDIUMTEXT NOT NULL COMMENT '修改前后的内容JSON，导入时为导入摘要',
  f_updater VARCHAR(40) NOT NULL DEFAULT '' COMMENT '修改者ID',
  f_updater_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '修改者类型',
  f_update_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '修改时间',
  PRIMARY KEY (f_id),
  INDEX idx_bkn_business_term_change_kn (f_kn_id, f_update_time)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '业务术语修改记录';
