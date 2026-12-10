-- Copyright openbkn.ai
--
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

USE openbkn;

-- 业务知识设置：知识网络级，一个网络一行，无此行时按默认值
CREATE TABLE IF NOT EXISTS t_bkn_business_knowledge_setting (
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_rule_review TINYINT NOT NULL DEFAULT 0 COMMENT '规则是否须审核后生效',
  f_updater VARCHAR(40) NOT NULL DEFAULT '' COMMENT '修改者ID',
  f_updater_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '修改者类型',
  f_update_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '修改时间',
  PRIMARY KEY (f_kn_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '业务知识设置';

-- 业务规则转化记录：规则转为逻辑属性、指标或行动管控规则，一条规则可有多条
CREATE TABLE IF NOT EXISTS t_bkn_business_rule_conversion (
  f_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '记录ID',
  f_rule_id VARCHAR(40) NOT NULL DEFAULT '' COMMENT '规则ID',
  f_kn_id VARCHAR(128) NOT NULL DEFAULT '' COMMENT '业务知识网络ID',
  f_target_kind VARCHAR(16) NOT NULL DEFAULT '' COMMENT 'logic_property|metric|action_policy',
  f_target_id VARCHAR(512) NOT NULL DEFAULT '' COMMENT '转化结果：对象类ID/属性名、指标ID，或行动类ID/管控策略ID/管控规则ID',
  f_target_name VARCHAR(255) NOT NULL DEFAULT '' COMMENT '转化时的名称',
  f_rule_revision INT NOT NULL DEFAULT 0 COMMENT '转化时规则的修订号',
  f_creator VARCHAR(40) NOT NULL DEFAULT '' COMMENT '转化者ID',
  f_creator_type VARCHAR(20) NOT NULL DEFAULT '' COMMENT '转化者类型',
  f_create_time BIGINT(20) NOT NULL DEFAULT 0 COMMENT '转化时间',
  PRIMARY KEY (f_id),
  INDEX idx_bkn_business_rule_conversion_rule (f_kn_id, f_rule_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin COMMENT = '业务规则转化记录';
