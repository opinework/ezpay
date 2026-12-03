package handler

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"ezpay/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

func TestMonitorWalletSettlementBalances(t *testing.T) {
	for _, feeType := range []model.FeeType{model.FeeTypeBalance, model.FeeTypeDeduction} {
		t.Run(fmt.Sprint(feeType), func(t *testing.T) {
			db, merchant, now := monitorTestDB(t)
			order := monitorTestOrder(t, db, merchant.ID, "wallet-order", "10.00", now.Add(-time.Minute))
			if err := db.Model(&order).Update("fee_type", feeType).Error; err != nil {
				t.Fatal(err)
			}
			frozen := decimal.NewFromInt(7)
			if feeType == model.FeeTypeBalance {
				frozen = frozen.Add(order.Fee)
			}
			if err := db.Model(&merchant).Updates(map[string]interface{}{"balance": 100, "frozen_balance": frozen}).Error; err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func(index int) {
					defer wg.Done()
					receipt := testReceipt("a", now, "10.00")
					receipt.EventID = fmt.Sprintf("%064x", index+1)
					if _, _, err := applyMonitorReceipt(db, merchant.ID, receipt, now); err != nil {
						t.Error(err)
					}
				}(i)
			}
			wg.Wait()
			var after model.Merchant
			if err := db.First(&after, merchant.ID).Error; err != nil {
				t.Fatal(err)
			}
			wantBalance := decimal.NewFromInt(100).Add(order.SettlementAmount).Sub(order.Fee)
			if feeType == model.FeeTypeBalance {
				wantBalance = decimal.NewFromInt(100).Sub(order.Fee)
			}
			var paidEvents int64
			if err := db.Model(&model.MonitorEvent{}).Where("code = 1").Count(&paidEvents).Error; err != nil {
				t.Fatal(err)
			}
			if !after.Balance.Equal(wantBalance) || !after.FrozenBalance.Equal(decimal.NewFromInt(7)) || paidEvents != 1 {
				t.Fatalf("balance/frozen=%s/%s, want %s/7; settled events=%d", after.Balance, after.FrozenBalance, wantBalance, paidEvents)
			}
		})
	}
}

func TestMerchantConfirmationPersonalWalletBalance(t *testing.T) {
	for _, status := range []model.OrderStatus{model.OrderStatusPending, model.OrderStatusExpired} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			db, merchant, now := monitorTestDB(t)
			if err := db.AutoMigrate(&model.Wallet{}); err != nil {
				t.Fatal(err)
			}
			old := model.DB
			model.DB = db
			t.Cleanup(func() { model.DB = old })
			wallet := model.Wallet{MerchantID: merchant.ID, Chain: "wechat", Address: "personal", Status: 1}
			if err := db.Create(&wallet).Error; err != nil {
				t.Fatal(err)
			}
			order := monitorTestOrder(t, db, merchant.ID, "manual-wallet", "10.00", now.Add(-time.Minute))
			if err := db.Model(&order).Updates(map[string]interface{}{"wallet_id": wallet.ID, "fee_type": model.FeeTypeBalance, "status": status}).Error; err != nil {
				t.Fatal(err)
			}
			frozen := decimal.NewFromInt(7)
			if status == model.OrderStatusPending {
				frozen = frozen.Add(order.Fee)
			}
			if err := db.Model(&merchant).Updates(map[string]interface{}{"balance": 100, "frozen_balance": frozen}).Error; err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				response := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(response)
				ctx.Set("merchant_id", merchant.ID)
				ctx.Params = gin.Params{{Key: "trade_no", Value: order.TradeNo}}
				(&MerchantHandler{}).ConfirmPayment(ctx)
				var result struct {
					Code int `json:"code"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if (result.Code == 1) != (i == 0) {
					t.Fatalf("confirmation %d: %s", i, response.Body.String())
				}
			}
			var after model.Merchant
			if err := db.First(&after, merchant.ID).Error; err != nil {
				t.Fatal(err)
			}
			if !after.Balance.Equal(decimal.NewFromInt(100).Sub(order.Fee)) || !after.FrozenBalance.Equal(decimal.NewFromInt(7)) {
				t.Fatalf("personal confirmation: balance=%s, frozen=%s", after.Balance, after.FrozenBalance)
			}
			if err := db.First(&order, order.ID).Error; err != nil || order.Status != model.OrderStatusPaid {
				t.Fatalf("order status=%d, err=%v", order.Status, err)
			}
		})
	}
}
