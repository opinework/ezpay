package util

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

func TestIsValidNanoAddress(t *testing.T) {
	valid := "nano_1ipx847tk8o46pwxt5qjdbncjqcbwcc1rrmqnkztrfjy5k7z4imsrata9est"
	for _, address := range []string{valid, "nano_3jrwstf4qqaxps36py6ripnhqpjbjrfu14apdedk37uj51oic4g94qcabf1i", strings.Replace(valid, "nano_", "xrb_", 1)} {
		if !IsValidNanoAddress(address) {
			t.Errorf("%s should be valid", address)
		}
	}
	for _, address := range []string{
		valid[:len(valid)-1] + "u",                    // 校验和错误
		strings.Replace(valid, "nano_1", "nano_2", 1), // 非法首字符
		valid[:len(valid)-1],                          // 长度不足
		strings.ToUpper(valid),
		"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		"",
	} {
		if IsValidNanoAddress(address) {
			t.Errorf("%q should be invalid", address)
		}
	}
}

func TestNanoAmounts(t *testing.T) {
	amount, err := NanoRawToXNO("12345678000000000000000000000000")
	if err != nil || !amount.Equal(decimal.RequireFromString("12.345678")) {
		t.Fatalf("raw -> XNO: %s %v", amount, err)
	}
	if _, err := NanoRawToXNO("-1"); err == nil {
		t.Fatal("negative raw accepted")
	}
	if _, err := NanoRawToXNO("1.5"); err == nil {
		t.Fatal("fractional raw accepted")
	}
	raw, err := NanoXNOToRaw(decimal.RequireFromString("0.000001"))
	if err != nil || raw != "1000000000000000000000000" {
		t.Fatalf("XNO -> raw: %s %v", raw, err)
	}
	address := "nano_1ipx847tk8o46pwxt5qjdbncjqcbwcc1rrmqnkztrfjy5k7z4imsrata9est"
	if uri := NanoPaymentURI(address, decimal.RequireFromString("12.345678")); uri != "nano:"+address+"?amount=12345678000000000000000000000000" {
		t.Fatalf("uri: %s", uri)
	}
	if uri := NanoPaymentURI("not-an-address", decimal.NewFromInt(1)); uri != "not-an-address" {
		t.Fatalf("invalid address must not become a payment link: %s", uri)
	}
}
