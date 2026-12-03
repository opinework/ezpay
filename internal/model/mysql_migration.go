package model

import (
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Historical SQL used transaction_logs for account entries. Keep those entries
// and columns, but allow blockchain inserts to omit the obsolete required fields.
func migrateLegacyMySQLColumns() error {
	if DB.Dialector.Name() != "mysql" {
		return nil
	}
	var columns []struct {
		ColumnName    string
		ColumnType    string
		ColumnComment string
	}
	if err := DB.Raw(`SELECT COLUMN_NAME AS column_name, COLUMN_TYPE AS column_type, COLUMN_COMMENT AS column_comment
		FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'transaction_logs'
		AND COLUMN_NAME IN ('merchant_id', 'type') AND IS_NULLABLE = 'NO'`).Scan(&columns).Error; err != nil {
		return fmt.Errorf("inspect legacy transaction log columns: %w", err)
	}
	for _, column := range columns {
		// MySQL DDL requires a string literal for COMMENT, not a prepared parameter.
		comment := clause.Expr{SQL: DB.Dialector.Explain("?", column.ColumnComment)}
		if err := DB.Exec("ALTER TABLE ? MODIFY COLUMN ? "+column.ColumnType+" NULL DEFAULT NULL COMMENT ?",
			clause.Table{Name: "transaction_logs"}, clause.Column{Name: column.ColumnName}, comment).Error; err != nil {
			return fmt.Errorf("migrate legacy transaction_logs.%s: %w", column.ColumnName, err)
		}
	}
	return nil
}

func createMySQLSystemMerchant() error {
	// Session variables must be changed and restored on the same pooled connection.
	return DB.Connection(func(tx *gorm.DB) (err error) {
		var mode string
		if err = tx.Raw("SELECT @@SESSION.sql_mode").Scan(&mode).Error; err != nil {
			return err
		}
		if err = tx.Exec("SET SESSION sql_mode = CONCAT_WS(',', NULLIF(@@SESSION.sql_mode, ''), 'NO_AUTO_VALUE_ON_ZERO')").Error; err != nil {
			return err
		}
		defer func() {
			if restoreErr := tx.Exec("SET SESSION sql_mode = ?", mode).Error; restoreErr != nil && err == nil {
				err = restoreErr
			}
		}()
		err = tx.Exec("INSERT INTO merchants (id, p_id, name, `key`, password, status, created_at, updated_at) " +
			"VALUES (0, 'SYSTEM', '系统钱包', 'system_key', '', 1, NOW(), NOW()) " +
			"ON DUPLICATE KEY UPDATE p_id = 'SYSTEM'").Error
		return err
	})
}
