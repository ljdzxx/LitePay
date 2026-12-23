package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"litepay/internal/alipay"
	"litepay/internal/crypto"
	"litepay/internal/model"
	"litepay/internal/service"
	"litepay/internal/store"

	qrcode "github.com/skip2/go-qrcode"
)

type Server struct {
	engine     *service.Engine
	adminToken string
	mux        *http.ServeMux
}

func NewServer(engine *service.Engine, adminToken string) *Server {
	s := &Server{
		engine:     engine,
		adminToken: adminToken,
		mux:        http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.withPathNormalizeAndHeaders(s.mux)
}

func (s *Server) withPathNormalizeAndHeaders(next http.Handler) http.Handler {
	known := []string{
		"/submit.php", "/mapi.php", "/api.php", "/api/pay/query",
		"/api/cashier/status", "/api/cashier/qr.png", "/api/push/alipay",
		"/healthz", "/admin",
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")

		p := r.URL.Path
		if !strings.HasPrefix(p, "/api/admin/") && !strings.HasPrefix(p, "/pay/") {
			for _, suffix := range known {
				if p != suffix && strings.HasSuffix(p, suffix) {
					r2 := r.Clone(r.Context())
					r2.URL.Path = suffix
					next.ServeHTTP(w, r2)
					return
				}
			}
		if idx := strings.Index(p, "/pay/"); idx > 0 && !strings.Contains(p, "/api/pay/") {
				r2 := r.Clone(r.Context())
				r2.URL.Path = p[idx:]
				next.ServeHTTP(w, r2)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) registerRoutes() {
	// Health probe
	s.mux.HandleFunc("/healthz", s.handleHealthz)

	// 100% Standard EasyPay Compatible Endpoints (works seamlessly with new-api & sub2api, with or without subpath prefix)
	s.mux.HandleFunc("/submit.php", s.handleSubmitPHP)
	s.mux.HandleFunc("/mapi.php", s.handleMapiPHP)
	s.mux.HandleFunc("/api.php", s.handleApiPHP)
	s.mux.HandleFunc("/api/pay/query", s.handleSignedPayQuery)

	// Hosted Cashier UI & live status API & local QR PNG renderer
	s.mux.HandleFunc("/pay/", s.handleCashierPage)
	s.mux.HandleFunc("/api/cashier/status", s.handleCashierStatus)
	s.mux.HandleFunc("/api/cashier/qr.png", s.handleCashierQRImage)

	// Optional Route B: Real-time Android App Push (SmsForwarder) HMAC webhook
	s.mux.HandleFunc("/api/push/alipay", s.handleAlipayAppPush)

	// Embedded Single-Page Admin Console & REST APIs
	s.mux.HandleFunc("/admin", s.handleAdminPage)
	s.mux.HandleFunc("/admin/", s.handleAdminPage)
	s.mux.HandleFunc("/api/admin/overview", s.requireAdmin(s.handleAdminOverview))
	s.mux.HandleFunc("/api/admin/merchants", s.requireAdmin(s.handleAdminMerchants))
	s.mux.HandleFunc("/api/admin/merchants/rotate-key", s.requireAdmin(s.handleAdminRotateMerchantKey))
	s.mux.HandleFunc("/api/admin/accounts", s.requireAdmin(s.handleAdminAccounts))
	s.mux.HandleFunc("/api/admin/accounts/toggle", s.requireAdmin(s.handleAdminToggleAccount))
	s.mux.HandleFunc("/api/admin/accounts/probe", s.requireAdmin(s.handleAdminProbeAccount))
	s.mux.HandleFunc("/api/admin/accounts/delete", s.requireAdmin(s.handleAdminDeleteAccount))
	s.mux.HandleFunc("/api/admin/orders", s.requireAdmin(s.handleAdminOrders))
	s.mux.HandleFunc("/api/admin/orders/complete", s.requireAdmin(s.handleAdminCompleteOrder))
	s.mux.HandleFunc("/api/admin/orders/renotify", s.requireAdmin(s.handleAdminRenotifyOrder))
	s.mux.HandleFunc("/api/admin/bills", s.requireAdmin(s.handleAdminBills))
	s.mux.HandleFunc("/api/admin/bills/ignore", s.requireAdmin(s.handleAdminIgnoreBill))
	s.mux.HandleFunc("/api/admin/test-order", s.requireAdmin(s.handleAdminCreateTestOrder))
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ts": time.Now().Unix()})
}

// --- EasyPay Protocol Endpoints ---

func parseRequestParams(r *http.Request) (map[string]string, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, 1<<20)
	_ = r.ParseForm()
	out := make(map[string]string)
	for k, v := range r.URL.Query() {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	for k, v := range r.PostForm {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out, nil
}

func (s *Server) verifyMerchantSignedRequest(r *http.Request, params map[string]string) (*model.Merchant, error) {
	pid := strings.TrimSpace(params["pid"])
	sign := strings.TrimSpace(params["sign"])
	if pid == "" || sign == "" {
		return nil, errors.New("缺少商户号 pid 或签名 sign")
	}
	m, err := s.engine.Store().GetMerchantByPID(r.Context(), pid)
	if err != nil || !m.Enabled {
		return nil, errors.New("商户不存在或已停用")
	}
	if !crypto.VerifyEpayMD5(params, m.MerchantKey, sign) {
		return nil, errors.New("MD5 签名校验失败")
	}
	return m, nil
}

func (s *Server) resolvePublicBaseURL(r *http.Request) string {
	if cfgURL := s.engine.Config().PublicBaseURL; cfgURL != "" {
		return cfgURL
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if fwdHost := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); fwdHost != "" {
		host = strings.Split(fwdHost, ",")[0]
	}
	return scheme + "://" + host
}

// POST/GET /submit.php — Browser Form-Post or Redirect Checkout (used by new-api and sub2api popup mode)
func (s *Server) handleSubmitPHP(w http.ResponseWriter, r *http.Request) {
	params, err := parseRequestParams(r)
	if err != nil {
		s.renderErrorHTML(w, http.StatusBadRequest, "解析请求参数失败")
		return
	}
	if _, err := s.verifyMerchantSignedRequest(r, params); err != nil {
		s.renderErrorHTML(w, http.StatusBadRequest, err.Error())
		return
	}
	order, err := s.engine.CreateOrResumeOrder(r.Context(), service.CreateOrderInput{
		PID:         params["pid"],
		OutTradeNo:  params["out_trade_no"],
		PayType:     params["type"],
		ProductName: params["name"],
		Param:       params["param"],
		MoneyRaw:    params["money"],
		NotifyURL:   params["notify_url"],
		ReturnURL:   params["return_url"],
		ClientIP:    extractClientIP(r, params["clientip"]),
	})
	if err != nil {
		s.renderErrorHTML(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	http.Redirect(w, r, "/pay/"+url.PathEscape(order.TradeNo), http.StatusFound)
}

// POST /mapi.php — Server-to-Server API Checkout (used by sub2api qrcode/default mode)
// Note on float surcharge safety:
// Because static `fkx...` Alipay codes require showing the exact amount (`¥100.01` when floated) and countdown,
// returning `payurl` = our hosted cashier URL (`https://.../pay/<trade_no>`) ensures sub2api opens/redirects to our
// clear cashier page (and if real_money == base_money with no surcharge, we ALSO return `qrcode` = cashier URL or raw QR!).
// Wait: let's check how sub2api handles `mapi.php` response!
// In sub2api (`easypay.go:196-226`):
// `CreatePaymentResponse{TradeNo: resp.TradeNo, PayURL: resolve(resp.PayURL), QRCode: resolve(resp.QRCode)}`.
// If `QRCode` is non-empty, sub2api frontend renders `QRCode` directly as a QR canvas on `sub2.jucodex.com/purchase` showing `o.PayAmount` (the original `100.00`!).
// THINK ABOUT THAT FIRST-PRINCIPLES DETAIL:
// If sub2api user2 creates an order when `100.00` is locked on all accounts, LitePay assigns `100.01`!
// If `mapi.php` returned `qrcode: "https://qr.alipay.com/fkx..."` directly to sub2api, sub2api's own frontend modal would still display "¥100.00" instead of "¥100.01", so the user wouldn't know to type `100.01`!
// WHEREAS:
// - When `order.FloatCents == 0` (exact original price `¥100.00`! Which covers 99% of orders across multi-account pool):
//   `qrcode` = `order.QRCodeURL` (user scans directly inside sub2api modal AND pays `¥100.00`, seamless!) AND `payurl` = `cashierURL`!
// - When `order.FloatCents > 0` (e.g. `¥100.01` micro-increment):
//   If we omit `qrcode` and return `payurl` & `payurl2` = `cashierURL`, sub2api automatically redirects/opens our LitePay Cashier Page which prominently displays **`请严格支付 ¥100.01`**!
//   Even better: if the user scans a QR pointing to `cashierURL` inside Alipay App, our Cashier Page detects Alipay User-Agent, shows a huge **"实付 ¥100.01 — 点击立即拉起付款"** button that jumps straight into `order.QRCodeURL`!
// That completely eliminates any possibility of a sub2api `mapi.php` user missing the `+0.01` prompt!
func (s *Server) handleMapiPHP(w http.ResponseWriter, r *http.Request) {
	params, err := parseRequestParams(r)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"code": -1, "msg": "解析请求参数失败"})
		return
	}
	if _, err := s.verifyMerchantSignedRequest(r, params); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"code": -1, "msg": err.Error()})
		return
	}
	order, err := s.engine.CreateOrResumeOrder(r.Context(), service.CreateOrderInput{
		PID:         params["pid"],
		OutTradeNo:  params["out_trade_no"],
		PayType:     params["type"],
		ProductName: params["name"],
		Param:       params["param"],
		MoneyRaw:    params["money"],
		NotifyURL:   params["notify_url"],
		ReturnURL:   params["return_url"],
		ClientIP:    extractClientIP(r, params["clientip"]),
	})
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"code": -1, "msg": err.Error()})
		return
	}
	cashierURL := s.resolvePublicBaseURL(r) + "/pay/" + url.PathEscape(order.TradeNo)
	resp := map[string]any{
		"code":     1,
		"msg":      "success",
		"trade_no": order.TradeNo,
		"payurl":   cashierURL,
		"payurl2":  cashierURL,
	}
	if order.FloatCents == 0 {
		resp["qrcode"] = order.QRCodeURL
	}
	writeJSON(w, http.StatusOK, resp)
}

// GET/POST /api.php?act=order | act=refund (compatible with new-api `api_php` AND sub2api `queryOrder` / `Refund`)
func (s *Server) handleApiPHP(w http.ResponseWriter, r *http.Request) {
	params, err := parseRequestParams(r)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"code": -1, "msg": "invalid request"})
		return
	}
	act := strings.TrimSpace(params["act"])
	pid := strings.TrimSpace(params["pid"])
	key := strings.TrimSpace(params["key"])
	if pid == "" || key == "" {
		writeJSON(w, http.StatusOK, map[string]any{"code": -1, "msg": "请输入商户ID和商户密钥"})
		return
	}
	merchant, err := s.engine.Store().GetMerchantByPID(r.Context(), pid)
	if err != nil || subtle.ConstantTimeCompare([]byte(merchant.MerchantKey), []byte(key)) != 1 {
		writeJSON(w, http.StatusOK, map[string]any{"code": -1, "msg": "商户ID或密钥错误"})
		return
	}

	switch act {
	case "order":
		order, err := s.lookupMerchantOrder(r, pid, params["trade_no"], params["out_trade_no"])
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"code": -1, "msg": "订单号不存在"})
			return
		}
		statusStr := "0"
		if order.Status == model.OrderStatusPaid {
			statusStr = "1"
		}
		loc := alipay.AsiaShanghai()
		addTime := time.Unix(order.CreatedAt, 0).In(loc).Format("2006-01-02 15:04:05")
		endTime := ""
		if order.PaidAt > 0 {
			endTime = time.Unix(order.PaidAt, 0).In(loc).Format("2006-01-02 15:04:05")
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"code":         1,
			"msg":          "查询订单号成功！",
			"trade_no":     order.TradeNo,
			"out_trade_no": order.OutTradeNo,
			"api_trade_no": order.AlipayOrderNo,
			"type":         order.PayType,
			"pid":          order.PID,
			"addtime":      addTime,
			"endtime":      endTime,
			"name":         order.ProductName,
			"money":        order.RealMoney,
			"status":       statusStr,
			"param":        order.Param,
			"buyer":        order.BuyerAccount,
		})

	case "refund":
		_, err := s.engine.Store().MarkOrderRefunded(r.Context(), pid, params["trade_no"], params["out_trade_no"])
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, map[string]any{"code": -1, "msg": "订单不存在"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"code": -1, "msg": err.Error()})
			return
		}
		// Note: personal static collection codes have no API auto-refund; marking refunded records ledger state in LitePay.
		writeJSON(w, http.StatusOK, map[string]any{"code": 1, "msg": "已标记退款状态（个人收钱码请通过支付宝账单原路退回）"})

	default:
		writeJSON(w, http.StatusOK, map[string]any{"code": -4, "msg": "No Act!"})
	}
}

// POST /api/pay/query — MD5-signed query protocol (`code: 0` on success, compatible with new-api `api_pay_query`)
func (s *Server) handleSignedPayQuery(w http.ResponseWriter, r *http.Request) {
	params, err := parseRequestParams(r)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"code": -1, "msg": "invalid form"})
		return
	}
	merchant, err := s.verifyMerchantSignedRequest(r, params)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"code": -1, "msg": err.Error()})
		return
	}
	order, err := s.lookupMerchantOrder(r, merchant.PID, params["trade_no"], params["out_trade_no"])
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"code": 404, "msg": "订单不存在"})
		return
	}
	statusStr := "0"
	if order.Status == model.OrderStatusPaid {
		statusStr = "1"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"code":         0,
		"msg":          "success",
		"trade_no":     order.TradeNo,
		"out_trade_no": order.OutTradeNo,
		"type":         order.PayType,
		"pid":          order.PID,
		"money":        order.RealMoney,
		"status":       statusStr,
	})
}

func (s *Server) lookupMerchantOrder(r *http.Request, pid, tradeNo, outTradeNo string) (*model.Order, error) {
	tradeNo = strings.TrimSpace(tradeNo)
	outTradeNo = strings.TrimSpace(outTradeNo)
	if tradeNo != "" {
		o, err := s.engine.Store().GetOrderByTradeNo(r.Context(), tradeNo)
		if err != nil {
			return nil, err
		}
		if o.PID != pid {
			return nil, store.ErrNotFound
		}
		if outTradeNo != "" && o.OutTradeNo != outTradeNo {
			return nil, store.ErrNotFound
		}
		return o, nil
	}
	if outTradeNo != "" {
		return s.engine.Store().GetOrderByPIDAndOutTradeNo(r.Context(), pid, outTradeNo)
	}
	return nil, store.ErrNotFound
}

// --- Cashier Endpoints ---

func (s *Server) handleCashierStatus(w http.ResponseWriter, r *http.Request) {
	tradeNo := strings.TrimSpace(r.URL.Query().Get("trade_no"))
	if tradeNo == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "missing trade_no"})
		return
	}
	now := time.Now().Unix()
	_, _ = s.engine.Store().ReleaseExpiredLocks(r.Context(), now)

	order, err := s.engine.Store().GetOrderByTradeNo(r.Context(), tradeNo)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "msg": "订单不存在"})
		return
	}
	rem := order.ExpireAt - now
	if rem < 0 {
		rem = 0
	}
	returnURL := ""
	if order.Status == model.OrderStatusPaid {
		returnURL = s.engine.BuildSignedReturnURL(r.Context(), order)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"trade_no":          order.TradeNo,
		"out_trade_no":      order.OutTradeNo,
		"product_name":      order.ProductName,
		"base_money":        order.BaseMoney,
		"real_money":        order.RealMoney,
		"float_cents":       order.FloatCents,
		"status":            order.Status,
		"remaining_seconds": rem,
		"return_url":        returnURL,
		"qrcode_url":        order.QRCodeURL,
	})
}

// GET /api/cashier/qr.png?trade_no=... — Zero-CDN pure-Go PNG QR generator (never fails due to third-party JS CDN blocks!)
func (s *Server) handleCashierQRImage(w http.ResponseWriter, r *http.Request) {
	tradeNo := strings.TrimSpace(r.URL.Query().Get("trade_no"))
	order, err := s.engine.Store().GetOrderByTradeNo(r.Context(), tradeNo)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	now := time.Now().Unix()
	if order.Status != model.OrderStatusPending || order.ExpireAt <= now {
		http.Error(w, "order expired or completed", http.StatusGone)
		return
	}
	png, err := qrcode.Encode(order.QRCodeURL, qrcode.Medium, 300)
	if err != nil {
		http.Error(w, "qr encode error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

// --- Route B: Optional SmsForwarder / Android App Push HMAC Webhook ---
// POST /api/push/alipay?account_id=1&ts=1798000000&sign=<hmac_sha256_hex>
// JSON body: {"amount": "100.01", "title": "支付宝商家服务", "content": "收款金额 ¥100.01", "ts": 1798000000}
func (s *Server) handleAlipayAppPush(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "msg": "POST required"})
		return
	}
	accID, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("account_id")), 10, 64)
	if accID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "invalid account_id"})
		return
	}
	acc, err := s.engine.Store().GetAccount(r.Context(), accID, true)
	if err != nil || strings.TrimSpace(acc.PushSecret) == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "msg": "account or push_secret not found"})
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 65536))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "read body failed"})
		return
	}

	// Verify either Bearer token == PushSecret OR HMAC-SHA256(ts + "\n" + body, PushSecret)
	authOK := false
	if bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); strings.TrimSpace(bearer) != "" {
		authOK = subtle.ConstantTimeCompare([]byte(strings.TrimSpace(bearer)), []byte(acc.PushSecret)) == 1
	}
	if !authOK {
		tsStr := strings.TrimSpace(r.URL.Query().Get("ts"))
		sigStr := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("sign")))
		tsUnix, _ := strconv.ParseInt(tsStr, 10, 64)
		diff := time.Now().Unix() - tsUnix
		if diff < 0 {
			diff = -diff
		}
		if tsUnix > 0 && diff <= 300 && sigStr != "" {
			mac := hmac.New(sha256.New, []byte(acc.PushSecret))
			mac.Write([]byte(tsStr + "\n"))
			mac.Write(rawBody)
			expected := hex.EncodeToString(mac.Sum(nil))
			authOK = hmac.Equal([]byte(expected), []byte(sigStr))
		}
	}
	if !authOK {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "msg": "invalid push signature or token"})
		return
	}

	var payload struct {
		Amount  string `json:"amount"`
		Title   string `json:"title"`
		Content string `json:"content"`
		Ts      int64  `json:"ts"`
	}
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "invalid json"})
		return
	}
	amountStr := strings.TrimSpace(payload.Amount)
	if amountStr == "" {
		amountStr = extractAmountFromNotificationText(payload.Title + " " + payload.Content)
	}
	if amountStr == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": true, "msg": "no amount extracted"})
		return
	}
	matched, err := s.engine.IngestAppPushNotification(r.Context(), acc.ID, amountStr, payload.Ts, payload.Title+" "+payload.Content)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	tradeNo := ""
	if matched != nil {
		tradeNo = matched.TradeNo
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "matched": matched != nil, "trade_no": tradeNo})
}

func extractAmountFromNotificationText(text string) string {
	// Matches patterns like "收款100.01元", "收款金额 ¥ 100.00", "到账100元"
	for _, marker := range []string{"¥", "￥", "收款", "到账"} {
		idx := strings.Index(text, marker)
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(text[idx+len(marker):])
		rest = strings.TrimLeft(rest, "金额:：¥￥ \t")
		var num strings.Builder
		dotSeen := false
		for i := 0; i < len(rest); i++ {
			ch := rest[i]
			if ch >= '0' && ch <= '9' {
				num.WriteByte(ch)
			} else if ch == '.' && !dotSeen && num.Len() > 0 {
				dotSeen = true
				num.WriteByte(ch)
			} else {
				break
			}
		}
		if num.Len() > 0 {
			return strings.TrimRight(num.String(), ".")
		}
	}
	return ""
}

// --- Admin Authentication & REST APIs ---

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if tok == "" {
			if c, err := r.Cookie("litepay_admin_token"); err == nil {
				tok = strings.TrimSpace(c.Value)
			}
		}
		if tok == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(s.adminToken)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "msg": "未授权：请输入正确的 Admin Token"})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	_, _ = s.engine.Store().ReleaseExpiredLocks(r.Context(), time.Now().Unix())
	ov, err := s.engine.Store().GetOverview(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"overview":   ov,
		"public_url": s.resolvePublicBaseURL(r),
		"config": map[string]any{
			"order_ttl_sec":     int(s.engine.Config().OrderTTL.Seconds()),
			"late_grace_sec":    int(s.engine.Config().LateMatchGrace.Seconds()),
			"max_float_steps":   s.engine.Config().MaxFloatSteps,
			"poll_active_sec":   int(s.engine.Config().PollIntervalActive.Seconds()),
			"poll_idle_sec":     int(s.engine.Config().PollIntervalIdle.Seconds()),
			"fail_threshold":    s.engine.Config().HealthFailureThreshold,
			"encrypted_at_rest": s.engine.Config().SecretKey != "",
		},
	})
}

func (s *Server) handleAdminMerchants(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		reveal := r.URL.Query().Get("reveal") == "1"
		list, err := s.engine.Store().ListMerchants(r.Context(), reveal)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "msg": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "merchants": list})
	case http.MethodPost:
		var m model.Merchant
		if err := json.NewDecoder(io.LimitReader(r.Body, 65536)).Decode(&m); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
			return
		}
		saved, err := s.engine.Store().SaveMerchant(r.Context(), &m)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "merchant": saved})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
	}
}

func (s *Server) handleAdminRotateMerchantKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	var req struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "invalid id"})
		return
	}
	newKey, err := s.engine.Store().RotateMerchantKey(r.Context(), req.ID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "merchant_key": newKey})
}

func (s *Server) handleAdminAccounts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		list, err := s.engine.Store().ListAccounts(r.Context(), false, false)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "msg": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": list})
	case http.MethodPost:
		var acc model.AlipayAccount
		if err := json.NewDecoder(io.LimitReader(r.Body, 262144)).Decode(&acc); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
			return
		}
		// Pre-validate RSA key format right on save so typos are caught immediately!
		if strings.TrimSpace(acc.AppPrivateKey) != "" {
			if _, err := alipay.ParseRSAPrivateKey(acc.AppPrivateKey); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "应用私钥格式错误: " + err.Error()})
				return
			}
		}
		if strings.TrimSpace(acc.AlipayPublicKey) != "" {
			if _, err := alipay.ParseRSAPublicKey(acc.AlipayPublicKey); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "支付宝公钥格式错误: " + err.Error()})
				return
			}
		}
		saved, err := s.engine.Store().SaveAccount(r.Context(), &acc)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
			return
		}
		// Immediately run live probe if credentials exist
		if full, err := s.engine.Store().GetAccount(r.Context(), saved.ID, true); err == nil && full.AppID != "" && full.AppPrivateKey != "" {
			go s.engine.ProbeAndPollAccount(r.Context(), *full)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": saved})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
	}
}

func (s *Server) handleAdminToggleAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID      int64 `json:"id"`
		Enabled bool  `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	if err := s.engine.Store().SetAccountEnabled(r.Context(), req.ID, req.Enabled); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminProbeAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "invalid id"})
		return
	}
	acc, err := s.engine.Store().GetAccount(r.Context(), req.ID, true)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	if err := s.engine.ProbeAndPollAccount(r.Context(), *acc); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "msg": "探针检测失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "msg": "支付宝开放平台 RSA2 账单接口连通正常，通道已标记为健康！"})
}

func (s *Server) handleAdminDeleteAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "invalid id"})
		return
	}
	if err := s.engine.Store().DeleteAccount(r.Context(), req.ID); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminOrders(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var statusPtr *int
	if stStr := strings.TrimSpace(q.Get("status")); stStr != "" {
		if st, err := strconv.Atoi(stStr); err == nil {
			statusPtr = &st
		}
	}
	accID, _ := strconv.ParseInt(q.Get("account_id"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))

	_, _ = s.engine.Store().ReleaseExpiredLocks(r.Context(), time.Now().Unix())
	list, total, err := s.engine.Store().ListOrders(r.Context(), store.OrderFilter{
		Keyword:   q.Get("keyword"),
		Status:    statusPtr,
		AccountID: accID,
		PID:       q.Get("pid"),
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "orders": list, "total": total})
}

func (s *Server) handleAdminCompleteOrder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TradeNo string `json:"trade_no"`
		BillID  int64  `json:"bill_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.TradeNo) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "missing trade_no"})
		return
	}
	order, err := s.engine.Store().ManualCompleteOrder(r.Context(), req.TradeNo, req.BillID, "manual_admin")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	notifyErr := s.engine.DispatchNotify(r.Context(), order)
	msg := "补单成功，且下游回调已返回 success！"
	if notifyErr != nil {
		msg = "订单已标记成功，下游回调暂未成功（后台将自动重试）: " + notifyErr.Error()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "msg": msg, "order": order})
}

func (s *Server) handleAdminRenotifyOrder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TradeNo string `json:"trade_no"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.TradeNo) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "missing trade_no"})
		return
	}
	order, err := s.engine.Store().GetOrderByTradeNo(r.Context(), req.TradeNo)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "msg": "订单不存在"})
		return
	}
	if err := s.engine.DispatchNotify(r.Context(), order); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "msg": "重发回调失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "msg": "回调成功（下游返回 success）"})
}

func (s *Server) handleAdminBills(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("match_status")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	bills, err := s.engine.Store().ListBills(r.Context(), status, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bills": bills})
}

func (s *Server) handleAdminIgnoreBill(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "invalid bill id"})
		return
	}
	if err := s.engine.Store().IgnoreBill(r.Context(), req.ID); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminCreateTestOrder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Money string `json:"money"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Money) == "" {
		req.Money = "0.01"
	}
	merchants, err := s.engine.Store().ListMerchants(r.Context(), true)
	if err != nil || len(merchants) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": "请先创建至少一个商户"})
		return
	}
	m := merchants[0]
	base := s.resolvePublicBaseURL(r)
	outNo := fmt.Sprintf("TEST_%d", time.Now().UnixMilli())
	order, err := s.engine.CreateOrResumeOrder(r.Context(), service.CreateOrderInput{
		PID:         m.PID,
		OutTradeNo:  outNo,
		PayType:     "alipay",
		ProductName: "LitePay 连通性测试单",
		MoneyRaw:    req.Money,
		NotifyURL:   base + "/healthz",
		ReturnURL:   base + "/admin",
		ClientIP:    extractClientIP(r, ""),
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "msg": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"order":       order,
		"cashier_url": "/pay/" + order.TradeNo,
	})
}

func extractClientIP(r *http.Request, fallback string) string {
	if strings.TrimSpace(fallback) != "" {
		return strings.TrimSpace(fallback)
	}
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
		return cf
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
