package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"ezpay/internal/model"

	"github.com/shopspring/decimal"
)

// 真实的主网地址（校验和正确）
const (
	nanoTestAddress = "nano_1ipx847tk8o46pwxt5qjdbncjqcbwcc1rrmqnkztrfjy5k7z4imsrata9est"
	nanoTestPayer   = "nano_3jrwstf4qqaxps36py6ripnhqpjbjrfu14apdedk37uj51oic4g94qcabf1i"
)

func nanoHash(n int) string { return fmt.Sprintf("%064X", n) }

// fakeNanoNode 按 action 返回固定响应，并记录收到的请求
type fakeNanoNode struct {
	mu         sync.Mutex
	requests   []map[string]interface{}
	receivable interface{}
	blocksInfo interface{}
	history    interface{}
	historyFn  func(request map[string]interface{}) interface{}
}

func (f *fakeNanoNode) start(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("bad request: %v", err)
		}
		f.mu.Lock()
		f.requests = append(f.requests, request)
		f.mu.Unlock()
		var reply interface{} = map[string]string{"error": "unknown action"}
		switch request["action"] {
		case "receivable":
			reply = f.receivable
		case "blocks_info":
			reply = f.blocksInfo
		case "account_history":
			reply = f.history
			if f.historyFn != nil {
				reply = f.historyFn(request)
			}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(server.Close)
	client := NewRPCClient([]string{server.URL})
	client.SetCustomRateLimit(1000)
	service := GetBlockchainService()
	service.mu.Lock()
	old := service.rpcClients["nano"]
	service.rpcClients["nano"] = client
	service.mu.Unlock()
	t.Cleanup(func() {
		service.mu.Lock()
		service.rpcClients["nano"] = old
		service.mu.Unlock()
	})
}

func nanoRaw(xno string) string {
	return decimal.RequireFromString(xno).Shift(30).BigInt().String()
}

func TestScanNanoReadsConfirmedReceivableAndHistory(t *testing.T) {
	db, order := useReliabilityDB(t)
	db.Model(&order).Updates(map[string]interface{}{"channel": "local", "chain": "nano", "to_address": nanoTestAddress, "unique_amount": decimal.RequireFromString("1.5"),
		"created_at": time.Now().Add(-2 * time.Hour)})
	now := time.Now().Unix()
	node := &fakeNanoNode{
		receivable: map[string]interface{}{"blocks": map[string]interface{}{
			nanoHash(1): map[string]string{"amount": nanoRaw("12.345678"), "source": nanoTestPayer},
			nanoHash(2): map[string]string{"amount": nanoRaw("3"), "source": nanoTestPayer},             // 未确认
			nanoHash(3): map[string]string{"amount": "1000000000000000000000", "source": nanoTestPayer}, // 粉尘
		}},
		blocksInfo: map[string]interface{}{"blocks": map[string]interface{}{
			nanoHash(1): map[string]string{"confirmed": "true", "local_timestamp": strconv.FormatInt(now, 10)},
			nanoHash(2): map[string]string{"confirmed": "false", "local_timestamp": strconv.FormatInt(now, 10)},
			nanoHash(3): map[string]string{"confirmed": "true", "local_timestamp": strconv.FormatInt(now, 10)},
		}},
		history: map[string]interface{}{"history": []map[string]string{
			{"subtype": "receive", "account": nanoTestPayer, "amount": nanoRaw("7.5"), "link": nanoHash(10), "confirmed": "true", "local_timestamp": strconv.FormatInt(now-60, 10)},
			{"subtype": "open", "account": nanoTestPayer, "amount": nanoRaw("1"), "link": nanoHash(11), "confirmed": "true", "local_timestamp": strconv.FormatInt(now-3600, 10)},
			{"subtype": "receive", "account": nanoTestPayer, "amount": nanoRaw("2"), "link": nanoHash(12), "confirmed": "false", "local_timestamp": strconv.FormatInt(now, 10)},
			{"subtype": "receive", "account": nanoTestPayer, "amount": nanoRaw("2"), "link": nanoHash(13), "confirmed": "true", "local_timestamp": "0"},
			{"subtype": "send", "account": nanoTestPayer, "amount": nanoRaw("5"), "link": nanoHash(14), "confirmed": "true", "local_timestamp": strconv.FormatInt(now, 10)},
			// 同一笔付款已被 receivable 发现过：只保留一次
			{"subtype": "receive", "account": nanoTestPayer, "amount": nanoRaw("12.345678"), "link": nanoHash(1), "confirmed": "true", "local_timestamp": strconv.FormatInt(now, 10)},
		}},
	}
	node.start(t)

	transfers, err := GetBlockchainService().scanNano(&ChainListener{chain: "nano"}, map[string]bool{nanoTestAddress: true, "not-a-nano-address": true})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Transfer{}
	for _, transfer := range transfers {
		got[transfer.TxHash] = transfer
	}
	if len(transfers) != 3 || len(got) != 3 {
		t.Fatalf("want 3 transfers (receivable #1, history #10 and #11), got %d: %+v", len(transfers), transfers)
	}
	first := got[nanoHash(1)]
	if !first.Amount.Equal(decimal.RequireFromString("12.345678")) || first.From != nanoTestPayer || first.To != nanoTestAddress ||
		first.Chain != "nano" || first.EventID != "nano:"+nanoHash(1) || first.Timestamp.Unix() != now {
		t.Fatalf("receivable transfer: %+v", first)
	}
	if !got[nanoHash(10)].Amount.Equal(decimal.RequireFromString("7.5")) || got[nanoHash(11)].TxHash == "" {
		t.Fatalf("history transfers: %+v", got)
	}

	// 请求格式：receivable 带粉尘阈值和 source，history 用 raw 模式
	request := node.requests[0]
	// 阈值 = 最小待支付订单金额 1.5 XNO 减去半个 6 位小数单位
	if request["action"] != "receivable" || request["account"] != nanoTestAddress || request["threshold"] != nanoRaw("1.4999995") || request["source"] != "true" {
		t.Fatalf("receivable request: %v", request)
	}
	if last := node.requests[len(node.requests)-1]; last["action"] != "account_history" || last["raw"] != "true" {
		t.Fatalf("history request: %v", last)
	}
}

func TestScanNanoSkipsAddressesWithoutOpenOrders(t *testing.T) {
	useReliabilityDB(t)
	node := &fakeNanoNode{}
	node.start(t)
	transfers, err := GetBlockchainService().scanNano(&ChainListener{chain: "nano"}, map[string]bool{nanoTestAddress: true})
	if err != nil || len(transfers) != 0 || len(node.requests) != 0 {
		t.Fatalf("an address with no open order must not be queried: %v %v %d requests", transfers, err, len(node.requests))
	}
}

func TestScanNanoNewAccountAndNodeErrors(t *testing.T) {
	useReliabilityDB(t)
	node := &fakeNanoNode{
		receivable: map[string]string{"blocks": ""},
		history:    map[string]string{"error": "Account not found"},
	}
	node.start(t)
	transfers, err := GetBlockchainService().scanNanoAddress(&ChainListener{chain: "nano"}, nanoTestAddress)
	if err != nil || len(transfers) != 0 {
		t.Fatalf("an unopened account has nothing to scan: %v %v", transfers, err)
	}

	node.receivable = map[string]string{"error": "Internal error"}
	if _, err := GetBlockchainService().scanNanoAddress(&ChainListener{chain: "nano"}, nanoTestAddress); err == nil {
		t.Fatal("a node error must be reported")
	}
}

func TestNanoPaymentMatchesOrderOnce(t *testing.T) {
	db, order := useReliabilityDB(t)
	now := time.Now()
	unique := decimal.RequireFromString("12.345678")
	db.Model(&order).Updates(map[string]interface{}{"channel": "local", "chain": "nano", "type": "nano", "pay_currency": "XNO",
		"to_address": nanoTestAddress, "unique_amount": unique, "notify_url": ""})
	node := &fakeNanoNode{
		receivable: map[string]interface{}{"blocks": map[string]interface{}{
			nanoHash(1): map[string]string{"amount": nanoRaw("12.345678"), "source": nanoTestPayer},
			nanoHash(2): map[string]string{"amount": nanoRaw("12.345679"), "source": nanoTestPayer}, // 金额差 1 个单位，不匹配
		}},
		blocksInfo: map[string]interface{}{"blocks": map[string]interface{}{
			nanoHash(1): map[string]string{"confirmed": "true", "local_timestamp": strconv.FormatInt(now.Unix(), 10)},
			nanoHash(2): map[string]string{"confirmed": "true", "local_timestamp": strconv.FormatInt(now.Unix(), 10)},
		}},
		history: map[string]interface{}{"history": []interface{}{}},
	}
	node.start(t)

	scanAndProcess := func() int {
		transfers, err := GetBlockchainService().scanNano(&ChainListener{chain: "nano"}, map[string]bool{nanoTestAddress: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, transfer := range transfers {
			if err := GetBlockchainService().processTransfer(transfer); err != nil {
				t.Fatal(err)
			}
		}
		return len(transfers)
	}
	if n := scanAndProcess(); n != 2 {
		t.Fatalf("first scan found %d transfers", n)
	}

	var paid model.Order
	db.First(&paid, order.ID)
	if paid.Status != model.OrderStatusPaid || paid.TxHash != nanoHash(1) || paid.FromAddress != nanoTestPayer || !paid.ActualAmount.Equal(unique) {
		t.Fatalf("order not paid by the exact amount: %+v", paid)
	}
	var merchant model.Merchant
	db.First(&merchant, order.MerchantID)
	credited := merchant.Balance

	// 钱包接收后同一笔付款出现在历史里：已记录，不再处理
	node.receivable = map[string]string{"blocks": ""}
	node.history = map[string]interface{}{"history": []map[string]string{
		{"subtype": "receive", "account": nanoTestPayer, "amount": nanoRaw("12.345678"), "link": nanoHash(1), "confirmed": "true", "local_timestamp": strconv.FormatInt(now.Unix(), 10)},
	}}
	if n := scanAndProcess(); n != 0 {
		t.Fatalf("a processed payment was scanned again: %d", n)
	}
	db.First(&merchant, order.MerchantID)
	if !merchant.Balance.Equal(credited) {
		t.Fatalf("payment credited twice: %s -> %s", credited, merchant.Balance)
	}
	var logs int64
	db.Model(&model.TransactionLog{}).Where("chain = ?", "nano").Count(&logs)
	if logs != 2 {
		t.Fatalf("want 2 transaction logs (matched + unmatched), got %d", logs)
	}
}

func TestScanNanoFullReceivablePageIsAnError(t *testing.T) {
	useReliabilityDB(t)
	blocks := map[string]interface{}{}
	for i := 1; i <= nanoReceivableCount; i++ {
		blocks[nanoHash(i)] = map[string]string{"amount": nanoRaw("1"), "source": nanoTestPayer}
	}
	node := &fakeNanoNode{receivable: map[string]interface{}{"blocks": blocks}}
	node.start(t)
	if _, err := GetBlockchainService().scanNanoAddress(&ChainListener{chain: "nano"}, nanoTestAddress); err == nil {
		t.Fatal("a full receivable page must be reported, not treated as complete")
	}
}

func TestScanNanoHistoryPagesUntilOrderCreation(t *testing.T) {
	useReliabilityDB(t)
	now := time.Now()
	since := now.Add(-time.Hour)
	entry := func(n int, at time.Time) map[string]string {
		return map[string]string{"subtype": "receive", "account": nanoTestPayer, "amount": nanoRaw("1"), "link": nanoHash(n), "confirmed": "true", "local_timestamp": strconv.FormatInt(at.Unix(), 10)}
	}
	var heads []interface{}
	node := &fakeNanoNode{
		receivable: map[string]string{"blocks": ""},
		blocksInfo: map[string]interface{}{"blocks": map[string]interface{}{}},
		historyFn: func(request map[string]interface{}) interface{} {
			heads = append(heads, request["head"])
			if request["head"] == nil {
				page := make([]map[string]string, 0, nanoHistoryCount)
				for i := 0; i < nanoHistoryCount; i++ {
					page = append(page, entry(100+i, now.Add(-time.Duration(i)*time.Second)))
				}
				return map[string]interface{}{"history": page, "previous": nanoHash(999)}
			}
			// 第二页：一笔仍在订单之后，其余早于订单，翻页到此为止
			return map[string]interface{}{"history": []map[string]string{entry(500, since.Add(time.Minute)), entry(501, since.Add(-time.Minute)), entry(502, since.Add(-time.Hour))}, "previous": nanoHash(998)}
		},
	}
	node.start(t)
	transfers, err := GetBlockchainService().scanNanoAddressFrom(&ChainListener{chain: "nano"}, nanoTestAddress, nanoMinimumRaw, since)
	if err != nil {
		t.Fatal(err)
	}
	if len(transfers) != nanoHistoryCount+1 || len(heads) != 2 || heads[1] != nanoHash(999) {
		t.Fatalf("want %d transfers over 2 pages, got %d transfers, heads %v", nanoHistoryCount+1, len(transfers), heads)
	}
}
