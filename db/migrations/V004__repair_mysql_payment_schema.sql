-- Repair historical MySQL bootstrap schemas without deleting existing records.
-- Stop EzPay and select its database before running this script, then restart
-- the updated application to complete model migrations. Safe to run again.
SET NAMES utf8mb4;

DELIMITER $$
DROP PROCEDURE IF EXISTS ezpay_v004_add_column$$
CREATE PROCEDURE ezpay_v004_add_column(IN table_name_value VARCHAR(64), IN column_name_value VARCHAR(64), IN definition_value TEXT)
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = table_name_value AND COLUMN_NAME = column_name_value
  ) THEN
    SET @ezpay_v004_ddl = CONCAT('ALTER TABLE `', table_name_value, '` ADD COLUMN `', column_name_value, '` ', definition_value);
    PREPARE ezpay_v004_stmt FROM @ezpay_v004_ddl;
    EXECUTE ezpay_v004_stmt;
    DEALLOCATE PREPARE ezpay_v004_stmt;
  END IF;
END$$

DROP PROCEDURE IF EXISTS ezpay_v004_relax_legacy_column$$
CREATE PROCEDURE ezpay_v004_relax_legacy_column(IN column_name_value VARCHAR(64))
BEGIN
  DECLARE column_type_value TEXT;
  DECLARE column_comment_value TEXT;
  IF EXISTS (
    SELECT 1 FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'transaction_logs'
      AND COLUMN_NAME = column_name_value AND IS_NULLABLE = 'NO'
  ) THEN
    SELECT COLUMN_TYPE, COLUMN_COMMENT INTO column_type_value, column_comment_value
      FROM information_schema.COLUMNS
      WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'transaction_logs' AND COLUMN_NAME = column_name_value;
    SET @ezpay_v004_ddl = CONCAT('ALTER TABLE `transaction_logs` MODIFY COLUMN `', column_name_value, '` ',
      column_type_value, ' NULL DEFAULT NULL COMMENT ', QUOTE(column_comment_value));
    PREPARE ezpay_v004_stmt FROM @ezpay_v004_ddl;
    EXECUTE ezpay_v004_stmt;
    DEALLOCATE PREPARE ezpay_v004_stmt;
  END IF;
END$$
DELIMITER ;

CALL ezpay_v004_add_column('orders', 'currency', 'VARCHAR(10) DEFAULT ''USD''');
CALL ezpay_v004_add_column('orders', 'pay_amount', 'DECIMAL(18,6) NULL');
CALL ezpay_v004_add_column('orders', 'unique_amount', 'DECIMAL(18,6) NULL');
CALL ezpay_v004_add_column('orders', 'pay_currency', 'VARCHAR(10) NULL');
CALL ezpay_v004_add_column('orders', 'settlement_amount', 'DECIMAL(18,6) NULL');
CALL ezpay_v004_add_column('orders', 'fee_rate', 'DECIMAL(5,4) DEFAULT 0');
CALL ezpay_v004_add_column('orders', 'client_ip', 'VARCHAR(50) NULL');
CALL ezpay_v004_add_column('orders', 'channel_order_id', 'VARCHAR(100) NULL');
CALL ezpay_v004_add_column('orders', 'channel_pay_url', 'TEXT NULL');
CALL ezpay_v004_add_column('orders', 'notify_lease_until', 'DATETIME(3) NULL');
CALL ezpay_v004_add_column('orders', 'provider_checked_at', 'DATETIME(3) NULL');
CALL ezpay_v004_add_column('orders', 'payment_mode', 'VARCHAR(20) NULL');
CALL ezpay_v004_add_column('orders', 'official_app_id', 'VARCHAR(64) NULL');
CALL ezpay_v004_add_column('orders', 'official_merchant_id', 'VARCHAR(64) NULL');
CALL ezpay_v004_add_column('orders', 'deleted_at', 'DATETIME(3) NULL');
ALTER TABLE `orders` MODIFY COLUMN `channel_pay_url` TEXT NULL;

CALL ezpay_v004_relax_legacy_column('merchant_id');
CALL ezpay_v004_relax_legacy_column('type');
CALL ezpay_v004_add_column('transaction_logs', 'chain', 'VARCHAR(20) NOT NULL DEFAULT ''''');
CALL ezpay_v004_add_column('transaction_logs', 'tx_hash', 'VARCHAR(100) NOT NULL DEFAULT ''''');
CALL ezpay_v004_add_column('transaction_logs', 'event_id', 'VARCHAR(160) NULL');
CALL ezpay_v004_add_column('transaction_logs', 'from_address', 'VARCHAR(100) NULL');
CALL ezpay_v004_add_column('transaction_logs', 'to_address', 'VARCHAR(100) NULL');
CALL ezpay_v004_add_column('transaction_logs', 'block_number', 'BIGINT UNSIGNED NULL');
CALL ezpay_v004_add_column('transaction_logs', 'matched', 'TINYINT(1) DEFAULT 0');
CALL ezpay_v004_add_column('transaction_logs', 'order_id', 'BIGINT UNSIGNED NULL');
ALTER TABLE `transaction_logs` MODIFY COLUMN `amount` VARCHAR(50) NULL;

DROP PROCEDURE ezpay_v004_add_column;
DROP PROCEDURE ezpay_v004_relax_legacy_column;
SET @ezpay_v004_ddl = NULL;
