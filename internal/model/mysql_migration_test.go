package model

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mysqlclient "github.com/go-sql-driver/mysql"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func TestMySQLSchemaMigration(t *testing.T) {
	socket := os.Getenv("EZPAY_MONITOR_TEST_MYSQL_SOCKET")
	client := os.Getenv("EZPAY_TEST_MYSQL_CLIENT")
	if socket == "" || client == "" {
		t.Skip("requires isolated MySQL socket and client: EZPAY_MONITOR_TEST_MYSQL_SOCKET, EZPAY_TEST_MYSQL_CLIENT")
	}
	cfg := mysqlclient.NewConfig()
	cfg.User, cfg.Net, cfg.Addr, cfg.ParseTime = "root", "unix", socket, true
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	old := DB
	defer func() { DB = old }()
	for _, scenario := range []string{"empty", "bootstrap", "legacy", "legacy_sql_repair", "migration_runner", "migration_runner_retry"} {
		t.Run(scenario, func(t *testing.T) {
			name := fmt.Sprintf("ezpay_schema_test_%d", time.Now().UnixNano())
			if _, err := admin.Exec("CREATE DATABASE `" + name + "` CHARACTER SET utf8mb4"); err != nil {
				t.Fatal(err)
			}
			defer admin.Exec("DROP DATABASE `" + name + "`")
			runSQL := func(file string) {
				t.Helper()
				input, err := os.Open(filepath.Join("..", "..", "db", file))
				if err != nil {
					t.Fatal(err)
				}
				defer input.Close()
				cmd := exec.Command(client, "--no-defaults", "--protocol=SOCKET", "--socket="+socket, "--user=root", name)
				cmd.Stdin = input
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s: %v\n%s", file, err, out)
				}
			}
			cfg.DBName = name
			legacy, err := sql.Open("mysql", cfg.FormatDSN())
			if err != nil {
				t.Fatal(err)
			}
			defer legacy.Close()
			if scenario == "bootstrap" {
				runSQL("init.sql")
			} else if strings.HasPrefix(scenario, "legacy") {
				runSQL("migrations/V001__initial_schema.sql")
				if _, err := legacy.Exec("INSERT INTO transaction_logs (merchant_id, type, amount, remark) VALUES (1, 'order_income', 12.34, 'preserve me')"); err != nil {
					t.Fatal(err)
				}
				if scenario == "legacy_sql_repair" {
					runSQL("migrations/V004__repair_mysql_payment_schema.sql")
					runSQL("migrations/V004__repair_mysql_payment_schema.sql")
				}
			} else if strings.HasPrefix(scenario, "migration_runner") {
				migrationDir := ""
				if scenario == "migration_runner_retry" {
					migrationDir = t.TempDir()
					if err := os.WriteFile(filepath.Join(migrationDir, "V901__no_output.sql"), []byte("CREATE TABLE migration_marker (id INT PRIMARY KEY);\n"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(migrationDir, "V902__retry.sql"), []byte("INVALID SQL;\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				for i := 0; i < 2; i++ {
					cmd := exec.Command("bash", "../../db/migrate.sh", "up", "--yes")
					cmd.Env = append(os.Environ(), "DB_USER=root", "DB_SOCKET="+socket, "DB_NAME="+name,
						"DB_PASS=", "MYSQL_BIN="+client, "MYSQLDUMP_BIN="+filepath.Join(filepath.Dir(client), "mysqldump"),
						"EZPAY_BACKUP_DIR="+t.TempDir())
					if migrationDir != "" {
						cmd.Env = append(cmd.Env, "EZPAY_MIGRATIONS_DIR="+migrationDir)
					}
					out, err := cmd.CombinedOutput()
					if migrationDir != "" && i == 0 {
						if err == nil {
							t.Fatal("migration runner accepted invalid SQL")
						}
						var status, message string
						if err := legacy.QueryRow("SELECT status, error_message FROM database_migrations WHERE version='V902'").Scan(&status, &message); err != nil || status != "FAILED" || message == "" {
							t.Fatalf("failed migration not recorded: %q %q %v\n%s", status, message, err, out)
						}
						if err := os.WriteFile(filepath.Join(migrationDir, "V902__retry.sql"), []byte("INSERT INTO migration_marker VALUES (1);\n"), 0600); err != nil {
							t.Fatal(err)
						}
					} else if err != nil {
						t.Fatalf("migration runner: %v\n%s", err, out)
					}
				}
				var count int
				if err := legacy.QueryRow("SELECT COUNT(*) FROM database_migrations WHERE status='SUCCESS'").Scan(&count); err != nil || count != 2 {
					t.Fatalf("expected two applied migrations, count=%d, err=%v", count, err)
				}
			}
			if err := InitDBWithConfig("mysql", cfg.FormatDSN(), DefaultDBConfig); err != nil {
				t.Fatal(err)
			}
			db := DB
			sqlDB, _ := db.DB()
			defer sqlDB.Close()
			for i := 0; i < 2; i++ {
				if err := autoMigrate(); err != nil {
					t.Fatalf("repeat migration: %v", err)
				}
			}
			assertMySQLModelColumns(t, db)
			var systemCount int64
			if err := db.Model(&Merchant{}).Where("id=0 AND p_id='SYSTEM'").Count(&systemCount).Error; err != nil || systemCount != 1 {
				t.Fatalf("missing system merchant: count=%d, err=%v", systemCount, err)
			}
			var modeBefore, modeAfter string
			db.Raw("SELECT @@SESSION.sql_mode").Scan(&modeBefore)
			if err := createMySQLSystemMerchant(); err != nil {
				t.Fatal(err)
			}
			db.Raw("SELECT @@SESSION.sql_mode").Scan(&modeAfter)
			if modeBefore != modeAfter {
				t.Fatalf("session sql_mode changed: %q -> %q", modeBefore, modeAfter)
			}
			order := Order{TradeNo: "migration-test", OutTradeNo: "request", MerchantID: 1, Type: "usdt_trc20", PayCurrency: "USDT",
				Money: decimal.NewFromInt(10), CreatedAt: time.Now(), ExpiredAt: time.Now().Add(time.Hour)}
			if err := db.Create(&order).Error; err != nil {
				t.Fatalf("create order: %v", err)
			}
			event := "migration-event"
			log := TransactionLog{Chain: "trc20", TxHash: "migration-hash", EventID: &event, Amount: "10.000001"}
			if err := db.Create(&log).Error; err != nil {
				t.Fatalf("create blockchain log: %v", err)
			}
			if strings.HasPrefix(scenario, "legacy") {
				var remark string
				if err := legacy.QueryRow("SELECT remark FROM transaction_logs WHERE merchant_id=1 AND type='order_income'").Scan(&remark); err != nil || remark != "preserve me" {
					t.Fatalf("legacy data lost: remark=%q, err=%v", remark, err)
				}
			}
			duplicate := order
			duplicate.ID, duplicate.TradeNo = 0, "duplicate-request"
			if err := db.Create(&duplicate).Error; err == nil {
				t.Fatal("duplicate merchant request accepted")
			}
			log.ID = 0
			if err := db.Create(&log).Error; err == nil {
				t.Fatal("duplicate chain event accepted")
			}
			if scenario == "legacy" {
				if err := db.Migrator().DropIndex(&Order{}, "idx_orders_merchant_request"); err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&duplicate).Error; err != nil {
					t.Fatal(err)
				}
				if err := autoMigrate(); err == nil {
					t.Fatal("migration accepted duplicate merchant requests")
				}
			}
		})
	}
}

func assertMySQLModelColumns(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, value := range []interface{}{&Merchant{}, &Order{}, &Wallet{}, &SystemConfig{}, &TransactionLog{}, &Admin{},
		&Withdrawal{}, &APILog{}, &IPBlacklist{}, &WithdrawAddress{}, &AppVersion{}, &ExchangeRate{},
		&ExchangeRateHistory{}, &BlockScanProgress{}, &MonitorEvent{}, &OfficialPayment{}, &UpstreamPayment{}, &AmountLock{}} {
		stmt := &gorm.Statement{DB: db}
		if err := stmt.Parse(value); err != nil {
			t.Fatal(err)
		}
		columns, err := db.Migrator().ColumnTypes(value)
		if err != nil {
			t.Fatal(err)
		}
		existing := make(map[string]bool)
		for _, column := range columns {
			existing[column.Name()] = true
		}
		for _, name := range stmt.Schema.DBNames {
			if !existing[name] {
				t.Errorf("missing model column %s.%s", stmt.Table, name)
			}
		}
	}
}
