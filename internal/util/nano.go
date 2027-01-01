package util

import (
	"fmt"
	"math/big"
	"regexp"
	"strings"

	"github.com/shopspring/decimal"
	"golang.org/x/crypto/blake2b"
)

// Nano (XNO) 工具函数：地址校验、raw 与 XNO 换算、nano: 付款链接

var (
	nanoAddressPattern = regexp.MustCompile(`^(nano|xrb)_[13][13456789abcdefghijkmnopqrstuwxyz]{59}$`)
	nanoAlphabet       = "13456789abcdefghijkmnopqrstuwxyz"
	nanoRawExponent    = int32(30) // 1 XNO = 10^30 raw
)

// IsValidNanoAddress 校验 Nano 地址格式和 Blake2b 校验和
func IsValidNanoAddress(address string) bool {
	if !nanoAddressPattern.MatchString(address) {
		return false
	}
	encoded := address[strings.Index(address, "_")+1:]
	// 60 个字符 × 5 位 = 4 位填充 + 256 位公钥 + 40 位校验和
	bits := new(big.Int)
	for _, char := range encoded {
		bits.Lsh(bits, 5)
		bits.Or(bits, big.NewInt(int64(strings.IndexRune(nanoAlphabet, char))))
	}
	if bits.BitLen() > 296 {
		return false
	}
	decoded := bits.FillBytes(make([]byte, 37))
	publicKey, checksum := decoded[:32], decoded[32:]
	hash, err := blake2b.New(5, nil)
	if err != nil {
		return false
	}
	hash.Write(publicKey)
	expected := hash.Sum(nil)
	for i := range expected {
		if expected[i] != checksum[len(checksum)-1-i] {
			return false
		}
	}
	return true
}

// NanoRawToXNO 将 raw 整数字符串换算为 XNO
func NanoRawToXNO(raw string) (decimal.Decimal, error) {
	value, ok := new(big.Int).SetString(raw, 10)
	if !ok || value.Sign() < 0 {
		return decimal.Zero, fmt.Errorf("invalid raw amount: %q", raw)
	}
	return decimal.NewFromBigInt(value, -nanoRawExponent), nil
}

// NanoXNOToRaw 将 XNO 金额换算为 raw 整数字符串（金额最多 30 位小数）
func NanoXNOToRaw(amount decimal.Decimal) (string, error) {
	if amount.IsNegative() || amount.Exponent() < -nanoRawExponent {
		return "", fmt.Errorf("invalid XNO amount: %s", amount.String())
	}
	return amount.Shift(nanoRawExponent).BigInt().String(), nil
}

// NanoPaymentURI 生成钱包可识别的 nano: 付款链接（地址 + 精确 raw 金额）
func NanoPaymentURI(address string, amount decimal.Decimal) string {
	raw, err := NanoXNOToRaw(amount)
	if err != nil || !IsValidNanoAddress(address) {
		return address
	}
	return fmt.Sprintf("nano:%s?amount=%s", address, raw)
}
