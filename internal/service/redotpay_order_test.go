package service

import (
	"bytes"
	"html/template"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ezpay/internal/model"
	"github.com/shopspring/decimal"
)

func TestCreateRedotpayUIDOrder(t *testing.T) {
	db, old := useReliabilityDB(t)
	if err := db.Model(&model.Merchant{}).Where("id = ?", old.MerchantID).Update("wallet_mode", 1).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Wallet{Chain: "redotpay", Address: "12345678", Status: 1}).Error; err != nil {
		t.Fatal(err)
	}
	req := &CreateOrderRequest{MerchantPID: "official-test", Type: "redotpay", OutTradeNo: "uid-order", Name: "UID fixture", Money: "10", Currency: "USDT"}
	service := GetOrderService()
	if _, err := service.CreateOrder(req); err == nil {
		t.Fatal("RedotPay created orders while disabled by default")
	}
	if err := GetBlockchainService().EnableChain("redotpay"); err != nil {
		t.Fatal(err)
	}
	first, err := service.CreateOrder(req)
	if err != nil {
		t.Fatal(err)
	}
	if first.Type != "redotpay" || first.Chain != "redotpay" || first.PayCurrency != "USDT" || first.Address != "12345678" || first.Channel != "local" || first.UniqueAmount != "10" {
		t.Fatal("incorrect UID payment presentation", first)
	}
	req.OutTradeNo = "uid-second"
	second, err := service.CreateOrder(req)
	if err != nil || second.UniqueAmount == first.UniqueAmount {
		t.Fatal("unique payment amount not allocated", err)
	}
	req.OutTradeNo = "uid-upstream"
	req.Channel = "epay"
	if _, err := service.CreateOrder(req); err == nil {
		t.Fatal("UID order routed to incompatible upstream")
	}
	if err := GetBlockchainService().DisableChain("redotpay"); err != nil {
		t.Fatal(err)
	}
	req.Channel = "local"
	req.OutTradeNo = "disabled-uid-order"
	if _, err := service.CreateOrder(req); err == nil {
		t.Fatal("RedotPay created orders after disabled")
	}
}

func TestRedotpayCallbackRetry(t *testing.T) {
	db, order := useReliabilityDB(t)
	db.Model(&order).Updates(map[string]any{"type": "redotpay", "chain": "redotpay", "pay_currency": "USDT", "unique_amount": decimal.RequireFromString("10.123456"), "status": model.OrderStatusPaid, "notify_url": "https://8.8.8.8/notify", "notify_status": model.NotifyStatusFailed})
	db.Create(&model.SystemConfig{Key: model.ConfigKeyNotifyRetry, Value: "1"})
	calls := 0
	client := &http.Client{Transport: officialRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		q := r.URL.Query()
		if q.Get("type") != "redotpay" || q.Get("pay_currency") != "USDT" || q.Get("pay_amount") != "10.123456" || q.Get("trade_status") != "TRADE_SUCCESS" || q.Get("sign") == "" {
			t.Error("merchant notification currency/identity changed")
		}
		status, body := http.StatusOK, "success"
		if calls == 1 {
			status, body = http.StatusServiceUnavailable, "offline"
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	sender := &NotifyService{sem: make(chan struct{}, 1), client: client}
	sender.NotifyOrder(order.ID)
	var after model.Order
	db.First(&after, order.ID)
	if after.NotifyStatus != model.NotifyStatusFailed || after.NotifyLeaseUntil != nil {
		t.Fatal("failed callback cannot resume")
	}
	sender.NotifyOrder(order.ID)
	sender.NotifyOrder(order.ID)
	db.First(&after, order.ID)
	if calls != 2 || after.NotifyStatus != model.NotifyStatusSuccess || after.NotifyCount != 2 {
		t.Fatal("callback did not finish exactly once", calls, after.NotifyCount)
	}
}

func TestRedotpayCashierTemplate(t *testing.T) {
	tmpl, err := template.ParseFiles("../../web/templates/cashier.html")
	if err != nil {
		t.Fatal(err)
	}
	order := model.Order{TradeNo: "uid-fixture", Name: "UID fixture", Chain: "redotpay", ToAddress: "12345678", PayCurrency: "USDT", Currency: "USDT", UniqueAmount: decimal.RequireFromString("10.123456"), Rate: decimal.NewFromInt(1)}
	var output bytes.Buffer
	if err = tmpl.Execute(&output, map[string]any{"order": order, "isOfficial": false, "expiredAt": time.Now().Add(time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "RedotPay UID") || !strings.Contains(output.String(), "10.123456") || strings.Contains(output.String(), `id="qrcode"`) || strings.Contains(output.String(), "请务必确认转账网络为") {
		t.Fatal("UID cashier presented a blockchain payment")
	}
	if artifact := os.Getenv("TEST_ARTIFACTS_DIR"); artifact != "" {
		if err = os.WriteFile(filepath.Join(artifact, "redotpay-cashier.html"), output.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
