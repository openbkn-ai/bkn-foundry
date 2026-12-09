-- Copyright openbkn.ai
--
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

USE openbkn;

-- 业务术语：知识网络级的术语，不随版本分支，保存即生效
CREATE TABLE IF NOT EXISTS t_bkn_business_term (
  f_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '术语ID',
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_term VARCHAR(64) NOT NULL DEFAULT '' COMMENT '术语名',
  f_norm VARCHAR(255) NOT NULL DEFAULT '' COMMENT '统一大小写、全半角与空白后的术语名',
  f_definition MEDIUMTEXT NOT NULL COMMENT '释义',
  f_category VARCHAR(128) NOT NULL DEFAULT '' COMMENT '分类',
  f_source VARCHAR(512) NOT NULL DEFAULT '' COMMENT '来源',
  f_status VARCHAR(16) NOT NULL DEFAULT 'active' COMMENT 'candidate|active|disabled',
  f_origin VARCHAR(16) NOT NULL DEFAULT 'manual' COMMENT 'manual|import|ai|project',
  f_import_id VARCHAR(64) NOT NULL DEFAULT '' COMMENT '导入编号',
  f_creator VARCHAR(40) NOT NULL DEFAULT '' COMMENT '创建者ID',
  f_creator_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '创建者类型',
  f_create_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '创建时间',
  f_updater VARCHAR(40) NOT NULL DEFAULT '' COMMENT '更新者ID',
  f_updater_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '更新者类型',
  f_update_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '更新时间',
  PRIMARY KEY (f_id),
  UNIQUE KEY uk_bkn_business_term_norm (f_kn_id, f_norm)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '业务术语';

-- 业务术语的其他写法
CREATE TABLE IF NOT EXISTS t_bkn_business_term_spelling (
  f_term_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '术语ID',
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_text VARCHAR(64) NOT NULL DEFAULT '' COMMENT '写法',
  f_norm VARCHAR(255) NOT NULL DEFAULT '' COMMENT '统一大小写、全半角与空白后的写法',
  f_kind VARCHAR(16) NOT NULL DEFAULT 'alias' COMMENT 'english|abbreviation|alias',
  PRIMARY KEY (f_term_id, f_norm),
  INDEX idx_bkn_business_term_spelling_norm (f_kn_id, f_norm)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '业务术语其他写法';

-- 业务术语修改记录
CREATE TABLE IF NOT EXISTS t_bkn_business_term_change (
  f_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '记录ID',
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_term_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '术语ID，导入时为空',
  f_op VARCHAR(16) NOT NULL DEFAULT '' COMMENT 'create|update|confirm|disable|enable|delete|import',
  f_detail MEDIUMTEXT NOT NULL COMMENT '修改前后的内容JSON；导入时为导入编号、生效方式、新增方式与各类条数',
  f_updater VARCHAR(40) NOT NULL DEFAULT '' COMMENT '修改者ID',
  f_updater_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '修改者类型',
  f_update_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '修改时间',
  PRIMARY KEY (f_id),
  INDEX idx_bkn_business_term_change_kn (f_kn_id, f_update_time)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '业务术语修改记录';
