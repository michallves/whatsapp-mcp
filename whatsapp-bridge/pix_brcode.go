package main

import (
	"fmt"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

func emvField(id, value string) string {
	return fmt.Sprintf("%s%02d%s", id, len(value), value)
}

func pixASCII(s string, max int) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(strings.TrimSpace(s)) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if r < 32 || r > 126 {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if len(out) > max {
		out = strings.TrimSpace(out[:max])
	}
	return out
}

func pixTxID(txid string) string {
	var b strings.Builder
	for _, r := range txid {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "***"
	}
	if len(out) > 25 {
		out = out[:25]
	}
	return out
}

func crc16CCITT(data string) uint16 {
	crc := uint16(0xFFFF)
	for i := 0; i < len(data); i++ {
		crc ^= uint16(data[i]) << 8
		for bit := 0; bit < 8; bit++ {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// buildPixBRCode builds a static Pix "copia e cola" code (BR Code, EMV MPM).
func buildPixBRCode(key, merchantName, city, txid string, amountCents int64) (string, error) {
	key = strings.TrimSpace(key)
	name := pixASCII(merchantName, 25)
	cityName := pixASCII(city, 15)
	if key == "" || name == "" || cityName == "" {
		return "", fmt.Errorf("pix copia e cola needs key, merchant_name and city")
	}
	if len(key) > 77 {
		return "", fmt.Errorf("pix key is too long")
	}
	payload := emvField("00", "01") +
		emvField("26", emvField("00", "br.gov.bcb.pix")+emvField("01", key)) +
		emvField("52", "0000") +
		emvField("53", "986")
	if amountCents > 0 {
		payload += emvField("54", fmt.Sprintf("%d.%02d", amountCents/100, amountCents%100))
	}
	payload += emvField("58", "BR") +
		emvField("59", name) +
		emvField("60", cityName) +
		emvField("62", emvField("05", pixTxID(txid))) +
		"6304"
	return payload + fmt.Sprintf("%04X", crc16CCITT(payload)), nil
}
