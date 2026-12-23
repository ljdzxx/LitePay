package alipay

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const methodAccountLogQuery = "alipay.data.bill.accountlog.query"

// Credentials holds the Alipay Open Platform app credentials for an account.
type Credentials struct {
	GatewayURL      string
	AppID           string
	AppPrivateKey   string
	AlipayPublicKey string
	AppAuthToken    string
}

type Client struct {
	gatewayURL   string
	appID        string
	privateKey   *rsa.PrivateKey
	publicKey    *rsa.PublicKey
	appAuthToken string
	httpClient   *http.Client
}

type AccountLogItem struct {
	IwAccountLogID     string `json:"iw_account_log_id"`
	AlipayOrderNo      string `json:"alipay_order_no"`
	MerchantOutOrderNo string `json:"merchant_out_order_no"`
	TransAmount        string `json:"trans_amount"`
	Balance            string `json:"balance"`
	Direction          string `json:"direction"` // "收入" / "支出"
	Type               string `json:"type"`
	OtherAccount       string `json:"other_account"`
	TransMemo          string `json:"trans_memo"`
	TransDt            string `json:"trans_dt"` // "2026-12-23 14:43:12"
}

// UniqueBillKey derives a stable idempotency key for a raw bill item.
func (it AccountLogItem) UniqueBillKey() string {
	if s := strings.TrimSpace(it.IwAccountLogID); s != "" {
		return "iw:" + s
	}
	if s := strings.TrimSpace(it.AlipayOrderNo); s != "" {
		return "ali:" + s
	}
	raw := fmt.Sprintf("%s|%s|%s|%s|%s", it.TransDt, it.TransAmount, it.Direction, it.OtherAccount, it.TransMemo)
	sum := sha256.Sum256([]byte(raw))
	return "hash:" + base64.RawURLEncoding.EncodeToString(sum[:16])
}

// IsIncome returns true if the bill item represents positive incoming funds.
func (it AccountLogItem) IsIncome() (int64, bool) {
	dir := strings.TrimSpace(it.Direction)
	if strings.Contains(dir, "支出") {
		return 0, false
	}
	amt := strings.TrimSpace(it.TransAmount)
	if strings.HasPrefix(amt, "-") || amt == "" {
		return 0, false
	}
	amt = strings.TrimPrefix(amt, "+")
	cents, err := parseSignedAmountCents(amt)
	if err != nil || cents <= 0 {
		return 0, false
	}
	return cents, true
}

func parseSignedAmountCents(s string) (int64, error) {
	parts := strings.Split(strings.TrimSpace(s), ".")
	if len(parts) > 2 || parts[0] == "" {
		return 0, errors.New("invalid amount")
	}
	yuan, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || yuan < 0 {
		return 0, errors.New("invalid yuan")
	}
	var frac int64
	if len(parts) == 2 {
		f := parts[1]
		if len(f) > 2 {
			f = f[:2]
		} else if len(f) == 1 {
			f += "0"
		}
		if f != "" {
			frac, err = strconv.ParseInt(f, 10, 64)
			if err != nil {
				return 0, err
			}
		}
	}
	return yuan*100 + frac, nil
}

func NewClient(creds Credentials, httpClient *http.Client) (*Client, error) {
	gw := strings.TrimSpace(creds.GatewayURL)
	if gw == "" {
		gw = "https://openapi.alipay.com/gateway.do"
	}
	appID := strings.TrimSpace(creds.AppID)
	if appID == "" {
		return nil, errors.New("应用 APPID 不能为空")
	}
	priv, err := ParseRSAPrivateKey(creds.AppPrivateKey)
	if err != nil {
		return nil, fmt.Errorf("解析应用私钥失败: %w", err)
	}
	var pub *rsa.PublicKey
	if strings.TrimSpace(creds.AlipayPublicKey) != "" {
		pub, err = ParseRSAPublicKey(creds.AlipayPublicKey)
		if err != nil {
			return nil, fmt.Errorf("解析支付宝公钥失败: %w", err)
		}
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 12 * time.Second}
	}
	return &Client{
		gatewayURL:   gw,
		appID:        appID,
		privateKey:   priv,
		publicKey:    pub,
		appAuthToken: strings.TrimSpace(creds.AppAuthToken),
		httpClient:   httpClient,
	}, nil
}

// QueryAccountLogs calls alipay.data.bill.accountlog.query across pages and returns all items.
// Note: Alipay treats "no data in window" either as code="10000" with empty detail_list OR sub_code="BILL_NOT_EXIST" / similar;
// Wait: in Alipay Open Platform, alipay.data.bill.accountlog.query returns code="10000" with empty detail_list (or omits detail_list) when there are 0 bills!
func (c *Client) QueryAccountLogs(ctx context.Context, startTime, endTime time.Time) ([]AccountLogItem, error) {
	loc := AsiaShanghai()
	startStr := startTime.In(loc).Format("2006-01-02 15:04:05")
	endStr := endTime.In(loc).Format("2006-01-02 15:04:05")

	const pageSize = 2000
	const maxPages = 5
	var all []AccountLogItem

	for pageNo := 1; pageNo <= maxPages; pageNo++ {
		items, err := c.queryPage(ctx, startStr, endStr, pageNo, pageSize)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if len(items) < pageSize {
			break
		}
	}
	return all, nil
}

func (c *Client) queryPage(ctx context.Context, startStr, endStr string, pageNo, pageSize int) ([]AccountLogItem, error) {
	biz := map[string]any{
		"start_time": startStr,
		"end_time":   endStr,
		"page_no":    strconv.Itoa(pageNo),
		"page_size":  strconv.Itoa(pageSize),
	}
	bizBytes, err := json.Marshal(biz)
	if err != nil {
		return nil, err
	}

	params := map[string]string{
		"app_id":      c.appID,
		"method":      methodAccountLogQuery,
		"format":      "JSON",
		"charset":     "UTF-8",
		"sign_type":   "RSA2",
		"timestamp":   time.Now().In(AsiaShanghai()).Format("2006-01-02 15:04:05"),
		"version":     "1.0",
		"biz_content": string(bizBytes),
	}
	if c.appAuthToken != "" {
		params["app_auth_token"] = c.appAuthToken
	}
	sign, err := SignRSA2(params, c.privateKey)
	if err != nil {
		return nil, fmt.Errorf("RSA2 sign failed: %w", err)
	}
	params["sign"] = sign

	form := url.Values{}
	for k, v := range params {
		form.Set(k, v)
	}
	endpoint := c.gatewayURL
	if !strings.Contains(endpoint, "?") {
		endpoint += "?charset=UTF-8"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("alipay gateway HTTP %d", resp.StatusCode)
	}

	const respKey = "alipay_data_bill_accountlog_query_response"
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("invalid alipay JSON response: %w", err)
	}

	rawNode, ok := envelope[respKey]
	if !ok {
		if errNode, hasErr := envelope["error_response"]; hasErr {
			return nil, fmt.Errorf("alipay error_response: %s", string(errNode))
		}
		return nil, errors.New("missing alipay_data_bill_accountlog_query_response in payload")
	}

	if c.publicKey != nil {
		var respSign string
		if sigRaw, hasSig := envelope["sign"]; hasSig {
			_ = json.Unmarshal(sigRaw, &respSign)
		}
		if respSign == "" {
			return nil, errors.New("missing sign in alipay gateway response")
		}
		signedSlice, sliceErr := extractExactJSONObjectValue(body, respKey)
		if sliceErr != nil {
			signedSlice = bytes.TrimSpace(rawNode)
		}
		if err := VerifyRSA2Bytes(signedSlice, respSign, c.publicKey); err != nil {
			return nil, fmt.Errorf("支付宝响应公钥验签失败: %w", err)
		}
	}

	var parsed struct {
		Code       string           `json:"code"`
		Msg        string           `json:"msg"`
		SubCode    string           `json:"sub_code"`
		SubMsg     string           `json:"sub_msg"`
		DetailList []AccountLogItem `json:"detail_list"`
	}
	if err := json.Unmarshal(rawNode, &parsed); err != nil {
		return nil, fmt.Errorf("decode accountlog response: %w", err)
	}
	if parsed.Code != "10000" {
		// Some Alipay bill endpoints return sub_code when result set is empty
		if strings.EqualFold(parsed.SubCode, "BILL_NOT_EXIST") || strings.Contains(parsed.SubMsg, "记录不存在") {
			return nil, nil
		}
		return nil, fmt.Errorf("alipay code=%s msg=%s sub_code=%s sub_msg=%s", parsed.Code, parsed.Msg, parsed.SubCode, parsed.SubMsg)
	}
	return parsed.DetailList, nil
}

// extractExactJSONObjectValue locates `"<key>":` in raw JSON bytes and extracts the exact balanced `{...}` substring
// without re-serializing, preserving Alipay's exact escaping/whitespace for RSA2 signature verification.
func extractExactJSONObjectValue(raw []byte, key string) ([]byte, error) {
	needle := []byte(`"` + key + `"`)
	idx := bytes.Index(raw, needle)
	if idx < 0 {
		return nil, errors.New("key not found")
	}
	pos := idx + len(needle)
	for pos < len(raw) && (raw[pos] == ' ' || raw[pos] == '\t' || raw[pos] == '\r' || raw[pos] == '\n') {
		pos++
	}
	if pos >= len(raw) || raw[pos] != ':' {
		return nil, errors.New("colon not found")
	}
	pos++
	for pos < len(raw) && (raw[pos] == ' ' || raw[pos] == '\t' || raw[pos] == '\r' || raw[pos] == '\n') {
		pos++
	}
	if pos >= len(raw) || raw[pos] != '{' {
		return nil, errors.New("opening brace not found")
	}
	start := pos
	depth := 0
	inStr := false
	escaped := false
	for i := start; i < len(raw); i++ {
		ch := raw[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return raw[start : i+1], nil
			}
		}
	}
	return nil, errors.New("unbalanced JSON object")
}

// SignRSA2 builds the canonical Alipay sign content and signs with SHA256WithRSA.
func SignRSA2(params map[string]string, priv *rsa.PrivateKey) (string, error) {
	keys := make([]string, 0, len(params))
	for k, v := range params {
		if k == "sign" || strings.TrimSpace(v) == "" {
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
	digest := sha256.Sum256([]byte(sb.String()))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyRSA2Bytes verifies a base64 RSA2 signature against signedPayload (with Alipay `\/` fallback).
func VerifyRSA2Bytes(signedPayload []byte, base64Sig string, pub *rsa.PublicKey) error {
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(base64Sig))
	if err != nil {
		return err
	}
	digest := sha256.Sum256(signedPayload)
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err == nil {
		return nil
	}
	if bytes.Contains(signedPayload, []byte(`\/`)) {
		unescaped := bytes.ReplaceAll(signedPayload, []byte(`\/`), []byte(`/`))
		d2 := sha256.Sum256(unescaped)
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, d2[:], sig); err == nil {
			return nil
		}
	}
	return errors.New("signature mismatch")
}

// ParseRSAPrivateKey accepts either PEM-wrapped or raw single-line Base64 (Alipay Key Generator default) PKCS#8 or PKCS#1 keys.
func ParseRSAPrivateKey(raw string) (*rsa.PrivateKey, error) {
	der, err := decodePEMOrBase64(raw)
	if err != nil {
		return nil, err
	}
	if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("not an RSA private key")
		}
		return rk, nil
	}
	if rk, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return rk, nil
	}
	return nil, errors.New("unsupported RSA private key format (expected PKCS#8 or PKCS#1)")
}

// ParseRSAPublicKey accepts either PEM-wrapped or raw single-line Base64 PKIX or PKCS#1 public keys.
func ParseRSAPublicKey(raw string) (*rsa.PublicKey, error) {
	der, err := decodePEMOrBase64(raw)
	if err != nil {
		return nil, err
	}
	if pub, err := x509.ParsePKIXPublicKey(der); err == nil {
		rk, ok := pub.(*rsa.PublicKey)
		if !ok {
			return nil, errors.New("not an RSA public key")
		}
		return rk, nil
	}
	if rk, err := x509.ParsePKCS1PublicKey(der); err == nil {
		return rk, nil
	}
	return nil, errors.New("unsupported RSA public key format")
}

func decodePEMOrBase64(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty key")
	}
	if strings.Contains(s, "-----BEGIN") {
		blk, _ := pem.Decode([]byte(s))
		if blk == nil {
			return nil, errors.New("invalid PEM block")
		}
		return blk.Bytes, nil
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, s)
	return base64.StdEncoding.DecodeString(cleaned)
}

func AsiaShanghai() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

func ParseAlipayTime(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Now().Unix()
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s, AsiaShanghai())
	if err != nil {
		return time.Now().Unix()
	}
	return t.Unix()
}
