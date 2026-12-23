package web_test

import (
	"bytes"
	"context"
	stdcrypto "crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"litepay/internal/alipay"
	"litepay/internal/config"
	"litepay/internal/crypto"
	"litepay/internal/model"
	"litepay/internal/service"
	"litepay/internal/store"
	"litepay/internal/web"
)

func genRSAKeyPairBase64(t *testing.T) (privB64, pubB64 string, priv *rsa.PrivateKey, pub *rsa.PublicKey) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey: %v", err)
	}
	return base64.StdEncoding.EncodeToString(privDER), base64.StdEncoding.EncodeToString(pubDER), k, &k.PublicKey
}

func signMockAlipayNode(t *testing.T, nodeJSON string, alipayPriv *rsa.PrivateKey) string {
	t.Helper()
	digest := sha256.Sum256([]byte(nodeJSON))
	sig, err := rsa.SignPKCS1v15(rand.Reader, alipayPriv, stdcrypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("SignPKCS1v15: %v", err)
	}
	return fmt.Sprintf(`{"alipay_data_bill_accountlog_query_response":%s,"sign":%q}`, nodeJSON, base64.StdEncoding.EncodeToString(sig))
}

func TestLitePayEndToEnd_PoolMicroIncrement_RSABillMatch_CircuitBreaker_And_EpayCompat(t *testing.T) {
	ctx := context.Background()
	appPrivB64, appPubB64, _, appPub := genRSAKeyPairBase64(t)
	_, aliPubB64, aliPriv, _ := genRSAKeyPairBase64(t)
	_ = appPubB64

	var (
		mu          sync.Mutex
		mockBills   = map[string][]alipay.AccountLogItem{} // app_id -> bills
		failAppIDs  = map[string]bool{}
	)

	// 1. Mock Alipay OpenAPI Gateway (verifies incoming RSA2 signature & signs response with aliPriv!)
	mockAlipay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		params := make(map[string]string)
		for k, vals := range r.PostForm {
			if len(vals) > 0 {
				params[k] = vals[0]
			}
		}
		sign := params["sign"]
		// Verify LitePay's request RSA2 signature using appPub
		var keys []string
		for k, v := range params {
			if k != "sign" && v != "" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, k+"="+params[k])
		}
		if err := alipay.VerifyRSA2Bytes([]byte(strings.Join(parts, "&")), sign, appPub); err != nil {
			t.Errorf("mockAlipay request RSA2 signature verification failed: %v", err)
		}
		if params["method"] != "alipay.data.bill.accountlog.query" {
			t.Errorf("unexpected method: %s", params["method"])
		}

		appID := params["app_id"]
		mu.Lock()
		shouldFail := failAppIDs[appID]
		items := append([]alipay.AccountLogItem{}, mockBills[appID]...)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if shouldFail {
			node := `{"code":"40004","msg":"Business Failed","sub_code":"ISV.INSUFFICIENT_ISV_PERMISSIONS","sub_msg":"权限不足"}`
			_, _ = w.Write([]byte(signMockAlipayNode(t, node, aliPriv)))
			return
		}
		detailBytes, _ := json.Marshal(items)
		node := fmt.Sprintf(`{"code":"10000","msg":"Success","page_no":"1","page_size":"2000","total_size":"%d","detail_list":%s}`, len(items), string(detailBytes))
		_, _ = w.Write([]byte(signMockAlipayNode(t, node, aliPriv)))
	}))
	defer mockAlipay.Close()

	// 2. Mock Downstream Merchant (new-api / sub2api notify receiver)
	var (
		notifiedMu sync.Mutex
		notified   = map[string]url.Values{}
		notifyHits atomic.Int32
	)
	var litepayURL string
	const merchantPID = "1001"
	const merchantKey = "supersecret_epay_key_123"

	mockMerchant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		notifyHits.Add(1)
		q := r.URL.Query()
		flat := crypto.FlattenValues(q)

		// Verify sub2api strict parameter whitelist (no notify_url/return_url smuggling!)
		allowed := map[string]bool{
			"pid": true, "trade_no": true, "out_trade_no": true, "type": true,
			"name": true, "money": true, "trade_status": true, "param": true,
			"sign": true, "sign_type": true,
		}
		for k := range q {
			if !allowed[k] {
				t.Errorf("disallowed param in webhook callback: %s", k)
				http.Error(w, "fail", 400)
				return
			}
		}
		if !crypto.VerifyEpayMD5(flat, merchantKey, q.Get("sign")) {
			t.Errorf("invalid callback MD5 signature")
			_, _ = w.Write([]byte("fail"))
			return
		}

		// Simulate new-api & sub2api active server-to-server confirmation against /api.php?act=order!
		queryURL := fmt.Sprintf("%s/api.php?act=order&pid=%s&key=%s&out_trade_no=%s",
			litepayURL, merchantPID, merchantKey, url.QueryEscape(q.Get("out_trade_no")))
		resp, err := http.Get(queryURL)
		if err != nil {
			t.Errorf("active queryOrder failed: %v", err)
			_, _ = w.Write([]byte("fail"))
			return
		}
		defer resp.Body.Close()
		var qr struct {
			Code       int    `json:"code"`
			Status     string `json:"status"`
			Money      string `json:"money"`
			TradeNo    string `json:"trade_no"`
			OutTradeNo string `json:"out_trade_no"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&qr); err != nil {
			t.Errorf("decode queryOrder: %v", err)
			_, _ = w.Write([]byte("fail"))
			return
		}
		if qr.Code != 1 || qr.Status != "1" || qr.Money != q.Get("money") || qr.TradeNo != q.Get("trade_no") {
			t.Errorf("query confirmation mismatch: got %+v vs callback %v", qr, q)
			_, _ = w.Write([]byte("fail"))
			return
		}

		notifiedMu.Lock()
		notified[q.Get("out_trade_no")] = q
		notifiedMu.Unlock()
		_, _ = w.Write([]byte("success"))
	}))
	defer mockMerchant.Close()

	// 3. Initialize LitePay with in-memory encrypted SQLite
	st, err := store.Open(":memory:", "master-aes-256-secret-key")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	_, err = st.SaveMerchant(ctx, &model.Merchant{
		PID: merchantPID, Name: "new-api-and-sub2api", MerchantKey: merchantKey, Enabled: true,
	})
	if err != nil {
		t.Fatalf("SaveMerchant: %v", err)
	}

	acc1, err := st.SaveAccount(ctx, &model.AlipayAccount{
		Name:            "支付宝-LQQ",
		QRCodeURL:       "https://qr.alipay.com/fkx11149wqdai7ph2gvau6f",
		AppID:           "2021000000000001",
		AppPrivateKey:   appPrivB64,
		AlipayPublicKey: aliPubB64,
		PushSecret:      "push_secret_acc1",
		Enabled:         true,
		Weight:          50,
	})
	if err != nil {
		t.Fatalf("SaveAccount 1: %v", err)
	}
	acc2, err := st.SaveAccount(ctx, &model.AlipayAccount{
		Name:            "支付宝-LJ",
		QRCodeURL:       "https://qr.alipay.com/fkx22222ljtestqrcode",
		AppID:           "2021000000000002",
		AppPrivateKey:   appPrivB64,
		AlipayPublicKey: aliPubB64,
		PushSecret:      "push_secret_acc2",
		Enabled:         true,
		Weight:          50,
	})
	if err != nil {
		t.Fatalf("SaveAccount 2: %v", err)
	}

	cfg := config.Config{
		OrderTTL:               5 * time.Minute,
		LateMatchGrace:         2 * time.Minute,
		MaxFloatSteps:          20,
		PollIntervalActive:     2 * time.Second,
		PollIntervalIdle:       30 * time.Second,
		HealthFailureThreshold: 2,
		AlipayGatewayURL:       mockAlipay.URL,
	}
	engine := service.NewEngine(cfg, st)
	srv := web.NewServer(engine, "test-admin-token")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	litepayURL = ts.URL

	// Initial health probes -> both accounts become healthy!
	full1, _ := st.GetAccount(ctx, acc1.ID, true)
	full2, _ := st.GetAccount(ctx, acc2.ID, true)
	if err := engine.ProbeAndPollAccount(ctx, *full1); err != nil {
		t.Fatalf("probe acc1: %v", err)
	}
	if err := engine.ProbeAndPollAccount(ctx, *full2); err != nil {
		t.Fatalf("probe acc2: %v", err)
	}

	// 4. Test Concurrent Same-Amount (¥100.00) Orders Across 2-Account Pool (Strategy A)
	// 6 concurrent ¥100.00 orders should get:
	// - 2 orders at ¥100.00 (1 on LQQ, 1 on LJ)
	// - 2 orders at ¥100.01 (1 on LQQ, 1 on LJ)
	// - 2 orders at ¥100.02 (1 on LQQ, 1 on LJ)
	type mapiResp struct {
		Code    int    `json:"code"`
		Msg     string `json:"msg"`
		TradeNo string `json:"trade_no"`
		PayURL  string `json:"payurl"`
		QRCode  string `json:"qrcode"`
	}
	createViaMapi := func(outTradeNo, money string) mapiResp {
		params := map[string]string{
			"pid":          merchantPID,
			"type":         "alipay",
			"out_trade_no": outTradeNo,
			"notify_url":   mockMerchant.URL + "/api/user/epay/notify",
			"return_url":   mockMerchant.URL + "/console/log",
			"name":         "TUC" + money,
			"money":        money,
		}
		params["sign"] = crypto.SignEpayMD5(params, merchantKey)
		params["sign_type"] = "MD5"
		form := url.Values{}
		for k, v := range params {
			form.Set(k, v)
		}
		resp, err := http.PostForm(ts.URL+"/mapi.php", form)
		if err != nil {
			t.Fatalf("post mapi.php: %v", err)
		}
		defer resp.Body.Close()
		var out mapiResp
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode mapi: %v", err)
		}
		return out
	}

	var wg sync.WaitGroup
	results := make([]*model.Order, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			outNo := fmt.Sprintf("USR847NOtest0%d179800815%d", idx, idx)
			mr := createViaMapi(outNo, "100")
			if mr.Code != 1 {
				t.Errorf("order %d failed: %+v", idx, mr)
				return
			}
			o, err := st.GetOrderByTradeNo(ctx, mr.TradeNo)
			if err != nil {
				t.Errorf("GetOrderByTradeNo: %v", err)
				return
			}
			results[idx] = o
		}(i)
	}
	wg.Wait()

	seenSlots := map[string]bool{}
	amountCounts := map[int64]int{}
	var floatedOrderOnAcc1 *model.Order
	for _, o := range results {
		if o == nil {
			t.Fatalf("nil order in concurrent test")
		}
		slotKey := fmt.Sprintf("%d:%d", o.AccountID, o.RealMoneyCents)
		if seenSlots[slotKey] {
			t.Fatalf("duplicate active lock slot detected: %s", slotKey)
		}
		seenSlots[slotKey] = true
		amountCounts[o.RealMoneyCents]++
		if o.AccountID == acc1.ID && o.RealMoneyCents == 10001 {
			floatedOrderOnAcc1 = o
		}
	}
	if amountCounts[10000] != 2 || amountCounts[10001] != 2 || amountCounts[10002] != 2 {
		t.Fatalf("expected 2x100.00, 2x100.01, 2x100.02 across 2 accounts, got %v", amountCounts)
	}
	if floatedOrderOnAcc1 == nil {
		t.Fatalf("expected one order on acc1 with 100.01")
	}

	// 5. Simulate Buyer Paying ¥100.01 to Account 1 (`LQQ`) -> Official Alipay Bill API Returns Receipt
	nowCST := time.Now().In(alipay.AsiaShanghai()).Format("2006-01-02 15:04:05")
	mu.Lock()
	mockBills[acc1.AppID] = []alipay.AccountLogItem{
		{
			IwAccountLogID: "20261224000999888",
			AlipayOrderNo:  "2026122422001456789012345678",
			TransAmount:    "100.01",
			Direction:      "收入",
			Type:           "交易",
			OtherAccount:   "买家*某(138******99)",
			TransMemo:      "收钱码收款",
			TransDt:        nowCST,
		},
	}
	mu.Unlock()

	if err := engine.ProbeAndPollAccount(ctx, *full1); err != nil {
		t.Fatalf("poll acc1 after payment: %v", err)
	}

	// Wait briefly for async DispatchNotify goroutine
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		notifiedMu.Lock()
		_, ok := notified[floatedOrderOnAcc1.OutTradeNo]
		notifiedMu.Unlock()
		if ok {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	notifiedMu.Lock()
	cbVals, ok := notified[floatedOrderOnAcc1.OutTradeNo]
	notifiedMu.Unlock()
	if !ok {
		t.Fatalf("expected downstream webhook callback for %s", floatedOrderOnAcc1.OutTradeNo)
	}
	if cbVals.Get("money") != "100.01" || cbVals.Get("trade_status") != "TRADE_SUCCESS" {
		t.Fatalf("unexpected callback values: %v", cbVals)
	}

	// Verify `(acc1, 100.01)` lock was IMMEDIATELY released upon payment!
	paidOrd, _ := st.GetOrderByTradeNo(ctx, floatedOrderOnAcc1.TradeNo)
	if paidOrd.Status != model.OrderStatusPaid || paidOrd.LockActive != 0 {
		t.Fatalf("expected paid order with released lock_active=0, got status=%d lock=%d", paidOrd.Status, paidOrd.LockActive)
	}

	// Verify `/api/pay/query` (MD5 signed protocol) ALSO works!
	sqForm := url.Values{
		"pid":          {merchantPID},
		"out_trade_no": {floatedOrderOnAcc1.OutTradeNo},
		"timestamp":    {strconv.FormatInt(time.Now().Unix(), 10)},
	}
	sqForm.Set("sign", crypto.SignEpayMD5(crypto.FlattenValues(sqForm), merchantKey))
	sqForm.Set("sign_type", "MD5")
	sqResp, err := http.PostForm(ts.URL+"/api/pay/query", sqForm)
	if err != nil {
		t.Fatalf("post /api/pay/query: %v", err)
	}
	var sqData map[string]any
	_ = json.NewDecoder(sqResp.Body).Decode(&sqData)
	sqResp.Body.Close()
	if sqData["code"] != float64(0) || sqData["status"] != "1" || sqData["money"] != "100.01" {
		t.Fatalf("unexpected /api/pay/query response: %+v", sqData)
	}

	// 6. Test Route B: HMAC-Signed Android App Push Webhook (`/api/push/alipay`)
	// Find an unpaid pending order on acc2 (e.g. ¥100.02) and settle it via App Push!
	var pendingOnAcc2 *model.Order
	for _, o := range results {
		if o.AccountID == acc2.ID && o.RealMoneyCents == 10002 {
			pendingOnAcc2 = o
			break
		}
	}
	pushTS := strconv.FormatInt(time.Now().Unix(), 10)
	pushBody := []byte(`{"title":"支付宝商家服务","content":"收款金额 ¥100.02"}`)
	mac := hmac.New(sha256.New, []byte("push_secret_acc2"))
	mac.Write([]byte(pushTS + "\n"))
	mac.Write(pushBody)
	pushSig := hex.EncodeToString(mac.Sum(nil))

	pushURL := fmt.Sprintf("%s/api/push/alipay?account_id=%d&ts=%s&sign=%s", ts.URL, acc2.ID, pushTS, pushSig)
	pResp, err := http.Post(pushURL, "application/json", bytes.NewReader(pushBody))
	if err != nil {
		t.Fatalf("post app push: %v", err)
	}
	var pRes map[string]any
	_ = json.NewDecoder(pResp.Body).Decode(&pRes)
	pResp.Body.Close()
	if pRes["ok"] != true || pRes["matched"] != true || pRes["trade_no"] != pendingOnAcc2.TradeNo {
		t.Fatalf("expected app push to match %s, got %+v", pendingOnAcc2.TradeNo, pRes)
	}

	// 7. Test Pre-flight Circuit Breaker: Simulate Account 1 Failing Consecutively -> Auto-Excluded from Pool!
	mu.Lock()
	failAppIDs[acc1.AppID] = true
	mu.Unlock()

	_ = engine.ProbeAndPollAccount(ctx, *full1) // Failure 1 -> degraded
	_ = engine.ProbeAndPollAccount(ctx, *full1) // Failure 2 -> tripped!

	checkAcc1, _ := st.GetAccount(ctx, acc1.ID, false)
	if checkAcc1.HealthStatus != model.HealthTripped {
		t.Fatalf("expected acc1 health_status=tripped, got %s", checkAcc1.HealthStatus)
	}

	// Create 4 new ¥50.00 orders while Account 1 is tripped -> 100% MUST route ONLY to healthy Account 2!
	for i := 0; i < 4; i++ {
		mr := createViaMapi(fmt.Sprintf("SUB2_CB_TEST_%d", i), "50.00")
		if mr.Code != 1 {
			t.Fatalf("create order during circuit breaker failed: %+v", mr)
		}
		o, _ := st.GetOrderByTradeNo(ctx, mr.TradeNo)
		if o.AccountID != acc2.ID {
			t.Fatalf("expected tripped acc1 to be excluded! order routed to account %d", o.AccountID)
		}
	}

	// 8. Test Unmatched Bill Holding Pool + 1-Click Admin Reconciliation
	// Buyer accidentally typed ¥49.99 instead of ¥50.00 on Account 2
	mu.Lock()
	mockBills[acc2.AppID] = []alipay.AccountLogItem{
		{
			IwAccountLogID: "20261224000777666",
			AlipayOrderNo:  "2026122422001999888777666555",
			TransAmount:    "50.00", // Wait: let's test an amount with NO matching order, e.g. "88.88"
			Direction:      "收入",
			Type:           "交易",
			OtherAccount:   "手滑买家(139******00)",
			TransMemo:      "收钱码收款",
			TransDt:        nowCST,
		},
	}
	mockBills[acc2.AppID][0].TransAmount = "88.88"
	mu.Unlock()

	if err := engine.ProbeAndPollAccount(ctx, *full2); err != nil {
		t.Fatalf("poll acc2: %v", err)
	}
	unmatched, err := st.ListBills(ctx, model.BillMatchUnmatched, 10)
	if err != nil || len(unmatched) != 1 || unmatched[0].AmountCents != 8888 {
		t.Fatalf("expected 1 unmatched bill of 88.88, got %+v (err=%v)", unmatched, err)
	}

	// Create an 88.88 order that had already timed out earlier, then bind the unmatched bill via Admin API!
	mr88 := createViaMapi("USR999NOlate88", "88.88")
	reqBody, _ := json.Marshal(map[string]any{"trade_no": mr88.TradeNo, "bill_id": unmatched[0].ID})
	adminReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/admin/orders/complete", bytes.NewReader(reqBody))
	adminReq.Header.Set("Authorization", "Bearer test-admin-token")
	adminReq.Header.Set("Content-Type", "application/json")
	adminResp, err := http.DefaultClient.Do(adminReq)
	if err != nil {
		t.Fatalf("admin complete: %v", err)
	}
	var adminRes map[string]any
	_ = json.NewDecoder(adminResp.Body).Decode(&adminRes)
	adminResp.Body.Close()
	if adminRes["ok"] != true {
		t.Fatalf("expected admin manual complete ok=true, got %+v", adminRes)
	}

	notifiedMu.Lock()
	_, lateNotified := notified["USR999NOlate88"]
	notifiedMu.Unlock()
	if !lateNotified {
		t.Fatalf("expected manual complete to trigger downstream EasyPay webhook for USR999NOlate88")
	}

	// 9. Test /submit.php Form-Post Redirect -> Cashier HTML & Offline PNG QR Generation
	subParams := map[string]string{
		"pid":          merchantPID,
		"type":         "alipay",
		"out_trade_no": "USR1000NOsubmit99",
		"notify_url":   mockMerchant.URL + "/api/user/epay/notify",
		"return_url":   mockMerchant.URL + "/console/log",
		"name":         "VIP套餐",
		"money":        "18.80",
	}
	subParams["sign"] = crypto.SignEpayMD5(subParams, merchantKey)
	subParams["sign_type"] = "MD5"
	subForm := url.Values{}
	for k, v := range subParams {
		subForm.Set(k, v)
	}
	noRedir := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse },
	}
	subResp, err := noRedir.PostForm(ts.URL+"/submit.php", subForm)
	if err != nil {
		t.Fatalf("post /submit.php: %v", err)
	}
	subResp.Body.Close()
	if subResp.StatusCode != http.StatusFound || !strings.HasPrefix(subResp.Header.Get("Location"), "/pay/") {
		t.Fatalf("expected 302 to /pay/<trade_no>, got %d loc=%s", subResp.StatusCode, subResp.Header.Get("Location"))
	}
	cashierTradeNo := strings.TrimPrefix(subResp.Header.Get("Location"), "/pay/")

	pageResp, err := http.Get(ts.URL + "/pay/" + cashierTradeNo)
	if err != nil {
		t.Fatalf("get cashier page: %v", err)
	}
	var pageBuf bytes.Buffer
	_, _ = pageBuf.ReadFrom(pageResp.Body)
	pageResp.Body.Close()
	if pageResp.StatusCode != 200 || !strings.Contains(pageBuf.String(), "18.80") {
		t.Fatalf("cashier page did not render expected amount 18.80")
	}

	qrResp, err := http.Get(ts.URL + "/api/cashier/qr.png?trade_no=" + cashierTradeNo)
	if err != nil {
		t.Fatalf("get qr.png: %v", err)
	}
	qrHeader := make([]byte, 8)
	_, _ = qrResp.Body.Read(qrHeader)
	qrResp.Body.Close()
	if qrResp.StatusCode != 200 || !bytes.Equal(qrHeader[:4], []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("expected valid PNG QR image, got status=%d hdr=%x", qrResp.StatusCode, qrHeader)
	}
}
