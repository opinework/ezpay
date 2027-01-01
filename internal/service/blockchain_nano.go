package service

import (
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"time"

	"ezpay/internal/model"
	"ezpay/internal/util"

	"github.com/shopspring/decimal"
)

// Nano (XNO) 收款扫描
//
// Nano 没有全局区块高度：每个账户有自己的链。付款方发出 send 区块后，款项先处于
// "receivable"（待接收）状态，收款钱包接收后才出现在收款账户的历史里。因此每个
// 收款地址查询两处：
//   - receivable：已确认但钱包尚未接收的 send 区块；
//   - account_history：钱包已接收的 receive 区块（link 字段就是付款方的 send 区块哈希）。
//
// 两处都用付款方 send 区块的哈希作为 TxHash/EventID，同一笔付款无论在哪一处被发现都只处理一次。
// 只接受节点报告为已确认（confirmed）的区块。

const (
	nanoReceivableCount = 1000
	nanoHistoryCount    = 100
	nanoHistoryMaxPages = 10
	// 低于 0.000001 XNO 的区块不可能匹配订单（订单金额精确到 6 位小数），忽略以过滤粉尘。
	nanoMinimumRaw = "1000000000000000000000000"
)

var nanoHashPattern = regexp.MustCompile(`^[0-9A-Fa-f]{64}$`)

// nanoCall 调用 Nano 节点 RPC，返回解析后的 JSON 对象
func (s *BlockchainService) nanoCall(listener *ChainListener, request map[string]interface{}) (map[string]json.RawMessage, error) {
	rpcClient := s.rpcClients[listener.chain]
	if rpcClient == nil {
		return nil, fmt.Errorf("nano rpc client not configured")
	}
	body, err := rpcClient.PostJSON("", request)
	if err != nil {
		s.metrics.RecordRPCCall("nano", false, 0)
		return nil, err
	}
	s.metrics.RecordRPCCall("nano", true, 0)
	var result map[string]json.RawMessage
	if err := json.Unmarshal(body, &result); err != nil || result == nil {
		return nil, fmt.Errorf("invalid nano rpc response")
	}
	if rawErr, ok := result["error"]; ok {
		var message string
		_ = json.Unmarshal(rawErr, &message)
		// 尚未开户（从未接收过款项）的账户没有历史，不是错误
		if message == "Account not found" {
			return map[string]json.RawMessage{}, nil
		}
		return nil, fmt.Errorf("nano rpc error: %s", message)
	}
	return result, nil
}

// scanNano 扫描所有 Nano 收款地址
func (s *BlockchainService) scanNano(listener *ChainListener, addresses map[string]bool) ([]Transfer, error) {
	var transfers []Transfer
	seen := make(map[string]bool)
	for addr := range addresses {
		if !util.IsValidNanoAddress(addr) {
			continue
		}
		threshold, since, ok := nanoScanWindow(addr)
		if !ok {
			continue // 该地址没有待支付订单，无需查询节点
		}
		found, err := s.scanNanoAddressFrom(listener, addr, threshold, since)
		if err != nil {
			log.Printf("[nano] Failed to scan %s: %v", addr, err)
			continue
		}
		for _, transfer := range found {
			if seen[transfer.EventID] {
				continue
			}
			seen[transfer.EventID] = true
			transfers = append(transfers, transfer)
		}
	}
	return transfers, nil
}

type nanoBlockInfo struct {
	Amount         string `json:"amount"`
	LocalTimestamp string `json:"local_timestamp"`
	Confirmed      string `json:"confirmed"`
	BlockAccount   string `json:"block_account"`
}

type nanoHistoryEntry struct {
	Subtype        string `json:"subtype"`
	Account        string `json:"account"`
	Amount         string `json:"amount"`
	Link           string `json:"link"`
	LocalTimestamp string `json:"local_timestamp"`
	Confirmed      string `json:"confirmed"`
	Height         string `json:"height"`
}

type nanoHistoryPage struct {
	History  []nanoHistoryEntry `json:"history"`
	Previous string             `json:"previous"`
}

// nanoScanWindow 返回该地址上待支付（或刚过期）订单的最小金额（raw）和最早创建时间：
// 最小金额用作 receivable 的阈值，小于任何订单金额的区块不可能匹配，过滤掉它们可以避免粉尘区块挤占查询结果；
// 最早创建时间用来决定 account_history 翻到哪一页为止。
func nanoScanWindow(addr string) (string, time.Time, bool) {
	var rows []struct {
		Amount    decimal.Decimal
		CreatedAt time.Time
	}
	err := model.GetDB().Model(&model.Order{}).
		Where("chain = ? AND to_address = ? AND status IN (?,?) AND expired_at >= ?", "nano", addr,
			model.OrderStatusPending, model.OrderStatusExpired, time.Now().Add(-10*time.Minute)).
		Select("CASE WHEN unique_amount IS NULL OR unique_amount = 0 THEN usdt_amount ELSE unique_amount END AS amount, created_at").
		Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return "", time.Time{}, false
	}
	minimum, since := rows[0].Amount, rows[0].CreatedAt
	for _, row := range rows[1:] {
		if row.Amount.LessThan(minimum) {
			minimum = row.Amount
		}
		if row.CreatedAt.Before(since) {
			since = row.CreatedAt
		}
	}
	threshold := nanoThresholdRaw(minimum)
	return threshold, since, true
}

// nanoThresholdRaw 订单最小金额减去半个 6 位小数单位，不低于粉尘阈值
func nanoThresholdRaw(minimum decimal.Decimal) string {
	// 订单按 6 位小数匹配，留出半个单位的舍入空间
	minimum = minimum.Sub(decimal.New(5, -7))
	if minimum.LessThan(decimal.New(1, -6)) {
		return nanoMinimumRaw
	}
	raw, err := util.NanoXNOToRaw(minimum)
	if err != nil {
		return nanoMinimumRaw
	}
	return raw
}

// scanNanoAddress 查询一个收款地址的待接收与已接收款项（阈值为 0.000001 XNO）
func (s *BlockchainService) scanNanoAddress(listener *ChainListener, addr string) ([]Transfer, error) {
	return s.scanNanoAddressFrom(listener, addr, nanoMinimumRaw, time.Now().Add(-24*time.Hour))
}

// scanNanoAddressFrom 查询一个收款地址金额不小于 threshold（raw）的待接收款项，以及 since 之后的已接收款项
func (s *BlockchainService) scanNanoAddressFrom(listener *ChainListener, addr string, threshold string, since time.Time) ([]Transfer, error) {
	var transfers []Transfer

	// 1. 待接收（receivable）：{hash: {amount, source}}，节点默认只返回已确认的区块
	receivable, err := s.nanoCall(listener, map[string]interface{}{
		"action":    "receivable",
		"account":   addr,
		"count":     strconv.Itoa(nanoReceivableCount),
		"threshold": threshold,
		"source":    "true",
		"sorting":   "true",
	})
	if err != nil {
		return nil, err
	}
	var pending map[string]struct {
		Amount string `json:"amount"`
		Source string `json:"source"`
	}
	if rawBlocks, ok := receivable["blocks"]; ok && json.Unmarshal(rawBlocks, &pending) == nil && len(pending) >= nanoReceivableCount {
		// 满页说明还有没取到的待接收款项，新订单的付款可能就在其中，不能当作没有付款
		return nil, fmt.Errorf("receivable: %d pending blocks fill one page, receive them in the wallet", len(pending))
	}
	if len(pending) > 0 {
		hashes := make([]string, 0, len(pending))
		for hash := range pending {
			if nanoHashPattern.MatchString(hash) {
				hashes = append(hashes, hash)
			}
		}
		// 再用 blocks_info 取确认状态和时间戳
		info, err := s.nanoCall(listener, map[string]interface{}{
			"action": "blocks_info",
			"hashes": hashes,
		})
		if err != nil {
			return nil, err
		}
		var blocks map[string]nanoBlockInfo
		if rawInfo, ok := info["blocks"]; ok {
			_ = json.Unmarshal(rawInfo, &blocks)
		}
		for _, hash := range hashes {
			block, ok := blocks[hash]
			if !ok || block.Confirmed != "true" {
				continue
			}
			transfer, ok := nanoTransfer(hash, pending[hash].Source, addr, pending[hash].Amount, block.LocalTimestamp)
			if ok {
				transfers = append(transfers, transfer)
			}
		}
	}

	// 2. 已接收（account_history raw 模式）：receive 区块的 link 是付款方 send 区块哈希，account 是付款方
	// 按时间倒序翻页，直到早于该地址最早的订单
	var entries []nanoHistoryEntry
	head := ""
	for page := 0; ; page++ {
		if page == nanoHistoryMaxPages {
			return nil, fmt.Errorf("account_history: more than %d blocks since %s", nanoHistoryCount*nanoHistoryMaxPages, since.Format(time.RFC3339))
		}
		request := map[string]interface{}{
			"action":  "account_history",
			"account": addr,
			"count":   strconv.Itoa(nanoHistoryCount),
			"raw":     "true",
		}
		if head != "" {
			request["head"] = head
		}
		history, err := s.nanoCall(listener, request)
		if err != nil {
			return nil, err
		}
		var result nanoHistoryPage
		if rawHistory, ok := history["history"]; ok {
			_ = json.Unmarshal(rawHistory, &result.History)
		}
		if rawPrevious, ok := history["previous"]; ok {
			_ = json.Unmarshal(rawPrevious, &result.Previous)
		}
		older := false
		for _, entry := range result.History {
			if seconds, err := strconv.ParseInt(entry.LocalTimestamp, 10, 64); err == nil && seconds > 0 && seconds < since.Unix() {
				older = true
				break
			}
			entries = append(entries, entry)
		}
		if older || result.Previous == "" || len(result.History) < nanoHistoryCount {
			break
		}
		head = result.Previous
	}
	for _, entry := range entries {
		if (entry.Subtype != "receive" && entry.Subtype != "open") || entry.Confirmed != "true" {
			continue
		}
		// 没有时间戳的旧区块无法判断是否在订单有效期内，不参与匹配
		if seconds, err := strconv.ParseInt(entry.LocalTimestamp, 10, 64); err != nil || seconds <= 0 {
			continue
		}
		transfer, ok := nanoTransfer(entry.Link, entry.Account, addr, entry.Amount, entry.LocalTimestamp)
		if ok {
			transfers = append(transfers, transfer)
		}
	}

	return s.dropProcessedNano(transfers), nil
}

// nanoTransfer 把一笔 Nano 付款转换为通用的 Transfer
func nanoTransfer(sendHash, from, to, raw, localTimestamp string) (Transfer, bool) {
	if !nanoHashPattern.MatchString(sendHash) {
		return Transfer{}, false
	}
	amount, err := util.NanoRawToXNO(raw)
	if err != nil || !amount.GreaterThanOrEqual(decimal.New(1, -6)) {
		return Transfer{}, false
	}
	var timestamp time.Time
	if seconds, err := strconv.ParseInt(localTimestamp, 10, 64); err == nil && seconds > 0 {
		timestamp = time.Unix(seconds, 0)
	}
	hash := normalizeNanoHash(sendHash)
	return Transfer{
		TxHash:    hash,
		EventID:   "nano:" + hash,
		From:      from,
		To:        to,
		Amount:    amount,
		Chain:     "nano",
		Timestamp: timestamp,
	}, true
}

func normalizeNanoHash(hash string) string {
	out := []byte(hash)
	for i, c := range out {
		if c >= 'a' && c <= 'f' {
			out[i] = c - 'a' + 'A'
		}
	}
	return string(out)
}

// dropProcessedNano 过滤已记录过的付款（与其它链一样先按 tx_hash 查重，processTransfer 仍会按 event_id 再查一次）
func (s *BlockchainService) dropProcessedNano(transfers []Transfer) []Transfer {
	result := transfers[:0]
	for _, transfer := range transfers {
		var count int64
		model.GetDB().Model(&model.TransactionLog{}).Where("chain = ? AND tx_hash = ?", "nano", transfer.TxHash).Count(&count)
		if count > 0 {
			s.metrics.RecordDuplicateTx("nano")
			continue
		}
		result = append(result, transfer)
	}
	return result
}
