package service

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ezpay/internal/model"
	"github.com/shopspring/decimal"
)

func TestWithdrawalApplicationSQLite(t *testing.T) {
	for _, tc := range []struct {
		name, balance, frozen, amount, wantFrozen string
		wantError                                 bool
		rejectInsert                              bool
	}{
		{name: "reported_case", balance: "100", frozen: "0", amount: "50", wantFrozen: "50"},
		{name: "exact_available", balance: "70", frozen: "20", amount: "50", wantFrozen: "70"},
		{name: "decimal_amount", balance: "100.25", frozen: "0", amount: "50.25", wantFrozen: "50.25"},
		{name: "insufficient", balance: "100", frozen: "60", amount: "50", wantFrozen: "60", wantError: true},
		{name: "insert_rollback", balance: "100", frozen: "0", amount: "50", wantFrozen: "0", wantError: true, rejectInsert: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, order := useReliabilityDB(t)
			if err := db.Model(&model.Merchant{}).Where("id = ?", order.MerchantID).Updates(map[string]interface{}{
				"balance": tc.balance, "frozen_balance": tc.frozen,
			}).Error; err != nil {
				t.Fatal(err)
			}
			address := model.WithdrawAddress{MerchantID: order.MerchantID, Chain: "trc20", Address: "approved-test-address", Status: model.WithdrawAddressApproved}
			if err := db.Create(&address).Error; err != nil {
				t.Fatal(err)
			}
			if tc.rejectInsert {
				if err := db.Exec("CREATE TRIGGER reject_withdrawal BEFORE INSERT ON withdrawals BEGIN SELECT RAISE(ABORT, 'insert rejected'); END").Error; err != nil {
					t.Fatal(err)
				}
			}
			withdrawal, err := GetWithdrawService().CreateWithdrawal(order.MerchantID, &WithdrawRequest{AmountStr: tc.amount, AddressID: address.ID})
			if (err != nil) != tc.wantError {
				t.Fatalf("CreateWithdrawal error = %v, wantError = %t", err, tc.wantError)
			}
			var count int64
			if err := db.Model(&model.Withdrawal{}).Where("merchant_id = ?", order.MerchantID).Count(&count).Error; err != nil {
				t.Fatal(err)
			}
			wantCount := int64(1)
			if tc.wantError {
				wantCount = 0
			} else {
				var stored model.Withdrawal
				if err := db.First(&stored, withdrawal.ID).Error; err != nil {
					t.Fatal(err)
				}
				if stored.Status != model.WithdrawStatusPending || !stored.Amount.Equal(decimal.RequireFromString(tc.amount)) {
					t.Fatalf("incorrect application: %+v", stored)
				}
			}
			if count != wantCount {
				t.Fatalf("withdrawal count = %d, want %d", count, wantCount)
			}
			var merchant model.Merchant
			if err := db.First(&merchant, order.MerchantID).Error; err != nil {
				t.Fatal(err)
			}
			if !merchant.Balance.Equal(decimal.RequireFromString(tc.balance)) || !merchant.FrozenBalance.Equal(decimal.RequireFromString(tc.wantFrozen)) {
				t.Fatalf("balance/frozen = %s/%s, want %s/%s", merchant.Balance, merchant.FrozenBalance, tc.balance, tc.wantFrozen)
			}
		})
	}
}

func TestWithdrawalApplicationConcurrentReservations(t *testing.T) {
	db, order := useReliabilityDB(t)
	if err := db.Model(&model.Merchant{}).Where("id = ?", order.MerchantID).Update("balance", 100).Error; err != nil {
		t.Fatal(err)
	}
	address := model.WithdrawAddress{MerchantID: order.MerchantID, Chain: "trc20", Address: "approved-test-address", Status: model.WithdrawAddressApproved}
	if err := db.Create(&address).Error; err != nil {
		t.Fatal(err)
	}
	var successes atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := GetWithdrawService().CreateWithdrawal(order.MerchantID, &WithdrawRequest{Amount: 50, AddressID: address.ID}); err == nil {
				successes.Add(1)
			}
		}()
	}
	wg.Wait()
	var count int64
	if err := db.Model(&model.Withdrawal{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	var merchant model.Merchant
	if err := db.First(&merchant, order.MerchantID).Error; err != nil {
		t.Fatal(err)
	}
	if successes.Load() != 2 || count != 2 || !merchant.Balance.Equal(decimal.NewFromInt(100)) || !merchant.FrozenBalance.Equal(decimal.NewFromInt(100)) {
		t.Fatalf("successes=%d, records=%d, balance=%s, frozen=%s", successes.Load(), count, merchant.Balance, merchant.FrozenBalance)
	}
}

func TestOrderWalletSettlementBalances(t *testing.T) {
	for _, entry := range []string{"blockchain", "admin"} {
		for _, feeType := range []model.FeeType{model.FeeTypeBalance, model.FeeTypeDeduction} {
			for _, status := range []model.OrderStatus{model.OrderStatusPending, model.OrderStatusExpired} {
				t.Run(fmt.Sprintf("%s/fee_type_%d/status_%d", entry, feeType, status), func(t *testing.T) {
					db, order := useReliabilityDB(t)
					if err := db.Model(&order).Updates(map[string]interface{}{
						"channel": "local", "chain": "trc20", "to_address": "T-test", "notify_url": "", "fee_type": feeType, "status": status,
					}).Error; err != nil {
						t.Fatal(err)
					}
					// Seven dollars belong to other orders and must remain reserved.
					frozen := decimal.NewFromInt(7)
					if feeType == model.FeeTypeBalance && status == model.OrderStatusPending {
						frozen = frozen.Add(order.Fee)
					}
					if err := db.Model(&model.Merchant{}).Where("id = ?", order.MerchantID).Updates(map[string]interface{}{"balance": 100, "frozen_balance": frozen}).Error; err != nil {
						t.Fatal(err)
					}
					transfer := Transfer{Chain: "trc20", To: "T-test", TxHash: "wallet-settlement", Amount: order.UniqueAmount, Timestamp: time.Now()}
					for i := 0; i < 2; i++ {
						if entry == "blockchain" {
							if err := GetBlockchainService().processTransfer(transfer); err != nil {
								t.Fatal(err)
							}
						} else {
							err := GetOrderService().MarkOrderPaid(order.TradeNo, "manual-settlement", order.UniqueAmount)
							if (err != nil) != (i > 0) {
								t.Fatalf("confirmation %d: %v", i, err)
							}
						}
					}
					var merchant model.Merchant
					if err := db.First(&merchant, order.MerchantID).Error; err != nil {
						t.Fatal(err)
					}
					wantBalance := decimal.NewFromInt(100).Add(order.SettlementAmount).Sub(order.Fee)
					if feeType == model.FeeTypeBalance {
						wantBalance = decimal.NewFromInt(100).Sub(order.Fee)
					}
					if !merchant.Balance.Equal(wantBalance) || !merchant.FrozenBalance.Equal(decimal.NewFromInt(7)) {
						t.Fatalf("balance/frozen = %s/%s, want %s/7", merchant.Balance, merchant.FrozenBalance, wantBalance)
					}
					if err := db.First(&order, order.ID).Error; err != nil {
						t.Fatal(err)
					}
					var count int64
					if err := db.Model(&model.TransactionLog{}).Where("order_id = ? AND matched = ?", order.ID, true).Count(&count).Error; err != nil {
						t.Fatal(err)
					}
					wantLogs := int64(0)
					if entry == "blockchain" {
						wantLogs = 1
					}
					if order.Status != model.OrderStatusPaid || count != wantLogs {
						t.Fatalf("status=%d, transaction logs=%d", order.Status, count)
					}
				})
			}
		}
	}
}

func TestPersonalWalletOrderFreezesFeeSQLite(t *testing.T) {
	db, existing := useReliabilityDB(t)
	wallet := model.Wallet{MerchantID: existing.MerchantID, Chain: "trc20", Address: "T-personal", Status: 1}
	if err := db.Create(&wallet).Error; err != nil {
		t.Fatal(err)
	}
	response, err := GetOrderService().CreateOrder(&CreateOrderRequest{MerchantPID: "official-test", Type: "usdt_trc20", OutTradeNo: "personal-wallet", Name: "test", Money: "10", Currency: "USD", Channel: "local"})
	if err != nil {
		t.Fatal(err)
	}
	var order model.Order
	if err := db.Where("trade_no = ?", response.TradeNo).First(&order).Error; err != nil {
		t.Fatal(err)
	}
	var merchant model.Merchant
	if err := db.First(&merchant, existing.MerchantID).Error; err != nil {
		t.Fatal(err)
	}
	if order.FeeType != model.FeeTypeBalance || order.WalletID != wallet.ID || !merchant.FrozenBalance.Equal(order.Fee) {
		t.Fatalf("personal wallet fee not reserved: fee type=%d, wallet=%d, fee=%s, frozen=%s", order.FeeType, order.WalletID, order.Fee, merchant.FrozenBalance)
	}
	transfer := Transfer{Chain: "trc20", To: wallet.Address, TxHash: "personal-payment", Amount: order.UniqueAmount, Timestamp: time.Now()}
	for i := 0; i < 2; i++ {
		if err := GetBlockchainService().processTransfer(transfer); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.First(&merchant, existing.MerchantID).Error; err != nil {
		t.Fatal(err)
	}
	if !merchant.Balance.Equal(decimal.NewFromInt(10).Sub(order.Fee)) || !merchant.FrozenBalance.IsZero() {
		t.Fatalf("personal wallet settlement: balance=%s, frozen=%s, fee=%s", merchant.Balance, merchant.FrozenBalance, order.Fee)
	}
}
