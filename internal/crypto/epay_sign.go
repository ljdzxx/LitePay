package crypto

import (
	"crypto/hmac"
	"crypto/md5"
	"encoding/hex"
	"net/url"
	"sort"
	"strings"
)

// SignEpayMD5 computes the standard EasyPay MD5 signature:
// sort non-empty keys (excluding "sign" and "sign_type") alphabetically,
// join as "k1=v1&k2=v2..." (raw unescaped values), append merchantKey, and hex-encode MD5.
func SignEpayMD5(params map[string]string, merchantKey string) string {
	keys := make([]string, 0, len(params))
	for k, v := range params {
		if k == "sign" || k == "sign_type" || strings.TrimSpace(v) == "" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte('&')
		}
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(params[k])
	}
	sb.WriteString(merchantKey)
	sum := md5.Sum([]byte(sb.String()))
	return hex.EncodeToString(sum[:])
}

// VerifyEpayMD5 checks a constant-time match between sign and computed MD5(params, merchantKey).
func VerifyEpayMD5(params map[string]string, merchantKey, sign string) bool {
	sign = strings.ToLower(strings.TrimSpace(sign))
	if sign == "" || merchantKey == "" {
		return false
	}
	expected := SignEpayMD5(params, merchantKey)
	return hmac.Equal([]byte(expected), []byte(sign))
}

// FlattenValues extracts the first value of each key from url.Values.
func FlattenValues(v url.Values) map[string]string {
	out := make(map[string]string, len(v))
	for k, list := range v {
		if len(list) > 0 {
			out[k] = list[0]
		}
	}
	return out
}

// BuildSignedCallbackQuery builds a URL query string for notify_url / return_url
// strictly containing only allowed EasyPay notification parameters.
func BuildSignedCallbackQuery(pid, tradeNo, outTradeNo, payType, name, moneyStr, param, merchantKey string) url.Values {
	fields := map[string]string{
		"pid":          pid,
		"trade_no":     tradeNo,
		"out_trade_no": outTradeNo,
		"type":         payType,
		"name":         name,
		"money":        moneyStr,
		"trade_status": "TRADE_SUCCESS",
	}
	if strings.TrimSpace(param) != "" {
		fields["param"] = param
	}
	sign := SignEpayMD5(fields, merchantKey)

	q := url.Values{}
	for k, v := range fields {
		if v != "" {
			q.Set(k, v)
		}
	}
	q.Set("sign", sign)
	q.Set("sign_type", "MD5")
	return q
}
