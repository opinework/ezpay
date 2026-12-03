package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"ezpay/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

func TestRedotpayUIDPaymentMatchingAndReplay(t *testing.T) {
	db, merchant, now := monitorTestDB(t)
	order := monitorTestOrder(t, db, merchant.ID, "uid-order", "10.123456", now.Add(-time.Minute))
	db.Model(&order).Updates(map[string]any{"chain": "redotpay", "type": "redotpay", "pay_currency": "USDT", "to_address": "12345678", "notify_url": "https://merchant.example.test/notify"})
	r := monitorReceipt{EventID: strings.Repeat("a", 64), Account: "87654321", TradeID: "uid-trade", ReceivedAt: now, Type: "redotpay", Price: "10.123456", Amount: decimal.RequireFromString("10.123456")}
	wrong, _, err := applyMonitorReceipt(db, merchant.ID, r, now)
	if err != nil || wrong.Code != 0 {
		t.Fatal("wrong UID paid order", err)
	}
	r.EventID = strings.Repeat("b", 64)
	r.Account = "12345678"
	event, created, err := applyMonitorReceipt(db, merchant.ID, r, now)
	if err != nil || !created || event.Code != 1 || event.OrderID != order.ID {
		t.Fatal("receipt not matched", event, err)
	}
	if !monitorBalance(t, db, merchant.ID).Equal(decimal.NewFromInt(98)) {
		t.Fatal("wrong settlement balance")
	}
	var saved model.Order
	db.First(&saved, order.ID)
	if saved.Status != model.OrderStatusPaid || saved.NotifyStatus != model.NotifyStatusFailed || saved.TxHash != r.TradeID || !saved.ActualAmount.Equal(r.Amount) {
		t.Fatal("payment/callback state not persisted", saved.Status, saved.NotifyStatus)
	}
	_, created, err = applyMonitorReceipt(db, merchant.ID, r, now.Add(time.Minute))
	if err != nil || created || !monitorBalance(t, db, merchant.ID).Equal(decimal.NewFromInt(98)) {
		t.Fatal("duplicate credited again", err)
	}
	r.Price = "99"
	r.Amount = decimal.NewFromInt(99)
	if _, _, err = applyMonitorReceipt(db, merchant.ID, r, now); err != errMonitorConflict {
		t.Fatal("mutated replay accepted", err)
	}
}

func TestRedotpayWireAuthenticationAndPrecision(t *testing.T) {
	db, merchant, now := monitorTestDB(t)
	previous := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = previous })
	gin.SetMode(gin.TestMode)
	router := gin.New()
	handler := &VmqHandler{}
	router.GET("/appPush", handler.monitorPush)
	trade := "wire-fixture"
	account := "12345678"
	hash := sha256.Sum256([]byte("ezpay-bill\nredotpay\n" + account + "\n" + trade))
	event := hex.EncodeToString(hash[:])
	q := url.Values{"v": {"3"}, "t": {fmt.Sprint(now.Unix())}, "event_id": {event}, "received_at": {fmt.Sprint(now.UnixMilli())}, "type": {"redotpay"}, "price": {"10.123456"}, "currency": {"USDT"}, "account": {account}, "trade_id": {trade}}
	request := func() map[string]any {
		payload := strings.Join([]string{"v3", "push", q.Get("t"), q.Get("event_id"), q.Get("received_at"), "redotpay", q.Get("price"), q.Get("currency"), q.Get("account"), q.Get("trade_id")}, "\n")
		q.Set("sign", monitorSign(payload, merchant.Key))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/appPush?"+q.Encode(), nil))
		var out map[string]any
		if json.Unmarshal(w.Body.Bytes(), &out) != nil || out["protocol"] != float64(3) {
			t.Fatal("wire response invalid")
		}
		return out
	}
	if out := request(); out["code"] != float64(0) || out["event_id"] != event {
		t.Fatal("unmatched event not reserved", out)
	}
	for key, value := range map[string]string{"currency": "CNY", "price": "10.1234567", "account": "other", "event_id": strings.Repeat("0", 64)} {
		old := q.Get(key)
		q.Set(key, value)
		if request()["code"] != float64(-1) {
			t.Fatal("invalid field accepted", key)
		}
		q.Set(key, old)
	}
	q.Set("price", "1e1000000000")
	if request()["code"] != float64(-1) {
		t.Fatal("exponential amount accepted")
	}
	q.Set("price", "10.12")
	if request()["code"] != float64(-1) {
		t.Fatal("changed event accepted")
	}
}

func TestRedotpayPersonalWalletFrozenFee(t *testing.T) {
	db, merchant, now := monitorTestDB(t)
	order := monitorTestOrder(t, db, merchant.ID, "uid-personal", "10", now.Add(-time.Minute))
	db.Model(&order).Updates(map[string]any{"chain": "redotpay", "pay_currency": "USDT", "to_address": "12345678", "fee_type": model.FeeTypeBalance})
	db.Model(&merchant).Update("frozen_balance", order.Fee)
	r := monitorReceipt{EventID: strings.Repeat("c", 64), Account: "12345678", TradeID: "personal-trade", ReceivedAt: now, Type: "redotpay", Price: "10", Amount: decimal.NewFromInt(10)}
	event, _, err := applyMonitorReceipt(db, merchant.ID, r, now)
	if err != nil || event.Code != 1 {
		t.Fatal("reserved fee was not loaded", err)
	}
	var after model.Merchant
	db.First(&after, merchant.ID)
	if !after.FrozenBalance.IsZero() || !after.Balance.Equal(merchant.Balance.Sub(order.Fee)) {
		t.Fatal("incorrect personal wallet settlement", after.Balance, after.FrozenBalance)
	}
}
