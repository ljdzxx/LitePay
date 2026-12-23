package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"litepay/internal/alipay"
	"litepay/internal/config"
	"litepay/internal/crypto"
	"litepay/internal/model"
	"litepay/internal/store"
)

var (
	ErrNoAvailableAccount = errors.New("当前无可用支付宝通道（可能均已触发风控限额或健康熔断）")
	ErrFloatExhausted     = errors.New("当前同金额并发订单过多，请稍后几秒再试")
)

type Engine struct {
	cfg        config.Config
	store      *store.Store
	httpClient *http.Client
	rrCounter  atomic.Uint64

	wakeMu  sync.Mutex
	wakeMap map[int64]chan struct{}
}

func NewEngine(cfg config.Config, st *store.Store) *Engine {
	return &Engine{
		cfg:        cfg,
		store:      st,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		wakeMap:    make(map[int64]chan struct{}),
	}
}

func (e *Engine) Store() *store.Store  { return e.store }
func (e *Engine) Config() config.Config { return e.cfg }

// WakeAccountPoller immediately triggers an account's polling goroutine when a new order is created on it.
func (e *Engine) WakeAccountPoller(accountID int64) {
	e.wakeMu.Lock()
	ch := e.wakeMap[accountID]
	e.wakeMu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (e *Engine) getWakeChan(accountID int64) chan struct{} {
	e.wakeMu.Lock()
	defer e.wakeMu.Unlock()
	ch, ok := e.wakeMap[accountID]
	if !ok {
		ch = make(chan struct{}, 1)
		e.wakeMap[accountID] = ch
	}
	return ch
}

type CreateOrderInput struct {
	PID         string
	OutTradeNo  string
	PayType     string
	ProductName string
	Param       string
	MoneyRaw    string
	NotifyURL   string
	ReturnURL   string
	ClientIP    string
}

// CreateOrResumeOrder validates parameters, resumes an existing pending/paid order for (pid, out_trade_no),
// or schedules across healthy accounts with Strategy A (0.00 -> +0.01 -> +0.02 ... micro-increment) and atomic SQLite slot lock.
func (e *Engine) CreateOrResumeOrder(ctx context.Context, in CreateOrderInput) (*model.Order, error) {
	in.PID = strings.TrimSpace(in.PID)
	in.OutTradeNo = strings.TrimSpace(in.OutTradeNo)
	in.PayType = strings.TrimSpace(in.PayType)
	if in.PayType == "" {
		in.PayType = "alipay"
	}
	if !strings.HasPrefix(in.PayType, "alipay") {
		return nil, fmt.Errorf("LitePay 仅专注支付宝收款，不支持 type=%s", in.PayType)
	}
	if in.OutTradeNo == "" || len(in.OutTradeNo) > 128 {
		return nil, errors.New("out_trade_no 无效")
	}
	if err := validateCallbackURL(in.NotifyURL, false); err != nil {
		return nil, fmt.Errorf("notify_url 无效: %w", err)
	}
	if err := validateCallbackURL(in.ReturnURL, true); err != nil {
		return nil, fmt.Errorf("return_url 无效: %w", err)
	}
	baseCents, err := model.ParseCNYToCents(in.MoneyRaw)
	if err != nil {
		return nil, fmt.Errorf("金额无效: %w", err)
	}

	now := time.Now()
	_, _ = e.store.ReleaseExpiredLocks(ctx, now.Unix())

	// Idempotent resume if merchant submits same (pid, out_trade_no)
	if existing, err := e.store.GetOrderByPIDAndOutTradeNo(ctx, in.PID, in.OutTradeNo); err == nil && existing != nil {
		if existing.Status == model.OrderStatusPaid || (existing.Status == model.OrderStatusPending && existing.ExpireAt > now.Unix()) {
			return existing, nil
		}
		return nil, errors.New("该商户单号对应的订单已超时关闭，请重新发起新订单")
	}

	accounts, err := e.store.ListAccounts(ctx, true, false)
	if err != nil {
		return nil, err
	}
	eligible := e.filterEligibleAccounts(ctx, accounts, baseCents, now)
	if len(eligible) == 0 {
		return nil, ErrNoAvailableAccount
	}

	// Build smooth weighted rotation order so accounts share traffic proportionally (e.g. LQQ 50 : LJ 50)
	ordered := e.orderAccountsByWeightedRotation(eligible)

	productName := strings.TrimSpace(in.ProductName)
	if productName == "" {
		productName = "在线充值"
	}

	// Strategy A (Automatic Micro-Increment):
	// Outer loop: floatDelta = 0 (+0.00 CNY), 1 (+0.01 CNY), ..., MaxFloatSteps (+0.20 CNY).
	// Inner loop: iterate across all eligible healthy accounts!
	// Why outer=delta, inner=accounts?
	// Because if Account LQQ's ¥100.00 is locked, Account LJ's ¥100.00 is checked FIRST so the second buyer ALSO gets exact original price ¥100.00!
	// Only when ALL accounts' ¥100.00 slots are simultaneously busy does it step up to ¥100.01!
	for step := 0; step <= e.cfg.MaxFloatSteps; step++ {
		realCents := baseCents + int64(step)
		realStr := model.FormatCents(realCents)

		for _, acc := range ordered {
			if acc.MaxAmountCents > 0 && realCents > acc.MaxAmountCents {
				continue
			}
			qrURL := acc.QRCodeURL
			if fixed, ok := acc.FixedQRCodes[realStr]; ok && strings.TrimSpace(fixed) != "" {
				qrURL = strings.TrimSpace(fixed)
			}

			order := &model.Order{
				TradeNo:        generate20DigitTradeNo(now),
				PID:            in.PID,
				OutTradeNo:     in.OutTradeNo,
				AccountID:      acc.ID,
				AccountName:    acc.Name,
				PayType:        "alipay",
				ProductName:    productName,
				Param:          strings.TrimSpace(in.Param),
				BaseMoneyCents: baseCents,
				RealMoneyCents: realCents,
				FloatCents:     int64(step),
				QRCodeURL:      qrURL,
				NotifyURL:      strings.TrimSpace(in.NotifyURL),
				ReturnURL:      strings.TrimSpace(in.ReturnURL),
				ClientIP:       strings.TrimSpace(in.ClientIP),
				CreatedAt:      now.Unix(),
				ExpireAt:       now.Add(e.cfg.OrderTTL).Unix(),
			}
			created, err := e.store.TryCreateLockedOrder(ctx, order)
			if errors.Is(err, store.ErrSlotOccupied) {
				continue
			}
			if err != nil {
				return nil, err
			}
			e.WakeAccountPoller(acc.ID)
			return created, nil
		}
	}

	return nil, ErrFloatExhausted
}

func (e *Engine) filterEligibleAccounts(ctx context.Context, accounts []model.AlipayAccount, baseCents int64, now time.Time) []model.AlipayAccount {
	var out []model.AlipayAccount
	hhmm := now.In(alipay.AsiaShanghai()).Format("15:04")

	for _, a := range accounts {
		if !a.Enabled {
			continue
		}
		// Pre-flight Circuit Breaker: NEVER dispatch orders to a tripped account!
		// Also require either Alipay API credentials OR PushSecret; if AppID is configured, require health != tripped.
		if a.HealthStatus == model.HealthTripped {
			continue
		}
		if a.AppID == "" && !a.HasPushSecret {
			continue
		}
		if a.MinAmountCents > 0 && baseCents < a.MinAmountCents {
			continue
		}
		if a.MaxAmountCents > 0 && baseCents > a.MaxAmountCents {
			continue
		}
		if !withinActiveTimeRange(hhmm, a.ActiveStartHHMM, a.ActiveEndHHMM) {
			continue
		}
		winCnt, winCents, dayCnt, dayCents, err := e.store.AccountWindowStats(ctx, a.ID, a.WindowMinutes, a.WindowStatMode, now)
		if err != nil {
			continue
		}
		if a.DailyMaxCount > 0 && dayCnt >= a.DailyMaxCount {
			continue
		}
		if a.DailyMaxAmountCents > 0 && dayCents+baseCents > a.DailyMaxAmountCents {
			continue
		}
		if a.WindowMinutes > 0 {
			if a.WindowMaxCount > 0 && winCnt >= a.WindowMaxCount {
				continue
			}
			if a.WindowMaxAmountCents > 0 && winCents+baseCents > a.WindowMaxAmountCents {
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

func withinActiveTimeRange(cur, start, end string) bool {
	start = strings.TrimSpace(start)
	end = strings.TrimSpace(end)
	if start == "" || end == "" {
		return true
	}
	if start <= end {
		return cur >= start && cur <= end
	}
	// Overnight window e.g. 22:00 -> 06:00
	return cur >= start || cur <= end
}

func (e *Engine) orderAccountsByWeightedRotation(accounts []model.AlipayAccount) []model.AlipayAccount {
	n := len(accounts)
	if n <= 1 {
		return accounts
	}
	// Build expanded weighted slots (capped to reasonable GCD-friendly size) to achieve smooth weighted round-robin
	totalWeight := 0
	for _, a := range accounts {
		w := a.Weight
		if w <= 0 {
			w = 1
		}
		totalWeight += w
	}
	pick := int(e.rrCounter.Add(1)-1) % totalWeight
	startIdx := 0
	accW := 0
	for i, a := range accounts {
		w := a.Weight
		if w <= 0 {
			w = 1
		}
		accW += w
		if pick < accW {
			startIdx = i
			break
		}
	}
	res := make([]model.AlipayAccount, 0, n)
	for i := 0; i < n; i++ {
		res = append(res, accounts[(startIdx+i)%n])
	}
	return res
}

func generate20DigitTradeNo(now time.Time) string {
	prefix := now.In(alipay.AsiaShanghai()).Format("20060102150405")
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return fmt.Sprintf("%s%06d", prefix, now.Nanosecond()%1_000_000)
	}
	return fmt.Sprintf("%s%06d", prefix, n.Int64())
}

func validateCallbackURL(raw string, optional bool) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if optional {
			return nil
		}
		return errors.New("不能为空")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("必须是有效的 HTTP(S) URL")
	}
	return nil
}

// --- Background Workers: Dynamic Account Supervisor, Expiry Sweeper, Webhook Notifier ---

func (e *Engine) StartBackgroundWorkers(ctx context.Context) {
	go e.runExpiryAndNotifyLoop(ctx)
	go e.runAccountPollerSupervisor(ctx)
}

func (e *Engine) runExpiryAndNotifyLoop(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now().Unix()
			_, _ = e.store.ReleaseExpiredLocks(ctx, now)

			due, err := e.store.ListDueNotifyOrders(ctx, now, 20)
			if err != nil {
				continue
			}
			for i := range due {
				e.DispatchNotify(ctx, &due[i])
			}
		}
	}
}

type accountWorkerHandle struct {
	cancel      context.CancelFunc
	fingerprint string
}

func (e *Engine) runAccountPollerSupervisor(ctx context.Context) {
	workers := make(map[int64]accountWorkerHandle)
	defer func() {
		for _, w := range workers {
			w.cancel()
		}
	}()

	syncWorkers := func() {
		accounts, err := e.store.ListAccounts(ctx, true, true)
		if err != nil {
			slog.Warn("list accounts for supervisor failed", "err", err)
			return
		}
		seen := make(map[int64]bool, len(accounts))
		for _, acc := range accounts {
			if strings.TrimSpace(acc.AppID) == "" || strings.TrimSpace(acc.AppPrivateKey) == "" {
				continue
			}
			seen[acc.ID] = true
			fp := fmt.Sprintf("%s|%d|%s", acc.AppID, acc.UpdatedAt, acc.AppAuthToken)
			if existing, ok := workers[acc.ID]; ok && existing.fingerprint == fp {
				continue
			}
			if existing, ok := workers[acc.ID]; ok {
				existing.cancel()
			}
			wCtx, cancel := context.WithCancel(ctx)
			workers[acc.ID] = accountWorkerHandle{cancel: cancel, fingerprint: fp}
			accCopy := acc
			go e.runSingleAccountPoller(wCtx, accCopy)
		}
		for id, w := range workers {
			if !seen[id] {
				w.cancel()
				delete(workers, id)
			}
		}
	}

	syncWorkers()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			syncWorkers()
		}
	}
}

func (e *Engine) runSingleAccountPoller(ctx context.Context, acc model.AlipayAccount) {
	wakeCh := e.getWakeChan(acc.ID)
	slog.Info("alipay bill poller started", "account_id", acc.ID, "name", acc.Name, "app_id", acc.AppID)

	// Immediate pre-flight probe on startup / config save!
	e.ProbeAndPollAccount(ctx, acc)

	for {
		nowUnix := time.Now().Unix()
		hasPending, _, _ := e.store.ActivePendingWindowForAccount(ctx, acc.ID, nowUnix, int64(e.cfg.LateMatchGrace.Seconds()))
		waitDur := e.cfg.PollIntervalIdle
		if hasPending {
			waitDur = e.cfg.PollIntervalActive
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			slog.Info("alipay bill poller stopped", "account_id", acc.ID, "name", acc.Name)
			return
		case <-wakeCh:
			timer.Stop()
		case <-timer.C:
		}
		e.ProbeAndPollAccount(ctx, acc)
	}
}

// ProbeAndPollAccount runs one Alipay bill query cycle for an account, updates health/circuit-breaker state,
// ingests all income bills into alipay_bills, and immediately triggers webhook notifications for matched orders.
func (e *Engine) ProbeAndPollAccount(ctx context.Context, acc model.AlipayAccount) error {
	client, err := alipay.NewClient(alipay.Credentials{
		GatewayURL:      e.cfg.AlipayGatewayURL,
		AppID:           acc.AppID,
		AppPrivateKey:   acc.AppPrivateKey,
		AlipayPublicKey: acc.AlipayPublicKey,
		AppAuthToken:    acc.AppAuthToken,
	}, e.httpClient)
	if err != nil {
		tripped, _ := e.store.UpdateAccountHealth(ctx, acc.ID, false, err.Error(), e.cfg.HealthFailureThreshold)
		if tripped {
			e.sendAlert(ctx, fmt.Sprintf("[LitePay 通道熔断] 支付宝通道 %s (#%d) 凭证无效已自动摘除: %v", acc.Name, acc.ID, err))
		}
		return err
	}

	now := time.Now()
	graceSec := int64(e.cfg.LateMatchGrace.Seconds())
	hasPending, earliestCreated, _ := e.store.ActivePendingWindowForAccount(ctx, acc.ID, now.Unix(), graceSec)

	// Query window:
	// - When active/pending orders exist: cover [earliestCreated - 15s, now + 60s] (clamped to max 30 min)
	// - When idle (heartbeat probe): cover [now - 5m, now + 60s] so even out-of-band receipts are recorded & health is verified!
	start := now.Add(-5 * time.Minute)
	if hasPending && earliestCreated > 0 {
		cand := time.Unix(earliestCreated-15, 0)
		minAllowed := now.Add(-30 * time.Minute)
		if cand.Before(minAllowed) {
			cand = minAllowed
		}
		if cand.Before(start) {
			start = cand
		}
	}
	end := now.Add(60 * time.Second)

	qCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	items, err := client.QueryAccountLogs(qCtx, start, end)
	if err != nil {
		slog.Warn("alipay bill query failed", "account_id", acc.ID, "name", acc.Name, "err", err)
		tripped, _ := e.store.UpdateAccountHealth(ctx, acc.ID, false, err.Error(), e.cfg.HealthFailureThreshold)
		if tripped {
			e.sendAlert(ctx, fmt.Sprintf("[LitePay 通道熔断] 支付宝通道 %s (#%d) 连续查账失败已自动从轮询池摘除: %v", acc.Name, acc.ID, err))
		}
		return err
	}

	_, _ = e.store.UpdateAccountHealth(ctx, acc.ID, true, "", e.cfg.HealthFailureThreshold)

	for _, it := range items {
		cents, ok := it.IsIncome()
		if !ok {
			continue
		}
		// Optional safety filter: skip internal Yu'E Bao redemption or refund credits if clearly marked
		if strings.Contains(it.Type, "退") && strings.Contains(it.TransMemo, "退款") {
			continue
		}
		alipayNo := strings.TrimSpace(it.AlipayOrderNo)
		if alipayNo == "" {
			alipayNo = strings.TrimSpace(it.IwAccountLogID)
		}
		bill := &model.AlipayBill{
			AccountID:     acc.ID,
			BillKey:       it.UniqueBillKey(),
			AlipayOrderNo: alipayNo,
			AmountCents:   cents,
			Direction:     strings.TrimSpace(it.Direction),
			OtherAccount:  strings.TrimSpace(it.OtherAccount),
			TransMemo:     strings.TrimSpace(it.TransMemo),
			TransType:     strings.TrimSpace(it.Type),
			TransTime:     alipay.ParseAlipayTime(it.TransDt),
			TransTimeRaw:  strings.TrimSpace(it.TransDt),
		}
		inserted, matched, err := e.store.IngestBillAndMatch(ctx, bill, graceSec)
		if err != nil {
			slog.Error("ingest bill failed", "account_id", acc.ID, "err", err)
			continue
		}
		if matched != nil {
			slog.Info("order matched via alipay bill API",
				"trade_no", matched.TradeNo, "out_trade_no", matched.OutTradeNo,
				"money", matched.RealMoney, "account", acc.Name, "alipay_no", alipayNo)
			go e.DispatchNotify(context.Background(), matched)
		} else if inserted && hasPending {
			slog.Warn("unmatched incoming alipay bill detected while orders pending",
				"account", acc.Name, "amount", model.FormatCents(cents), "trans_dt", it.TransDt)
		}
	}
	return nil
}

// IngestAppPushNotification handles optional Route B (SmsForwarder / App Push real-time notification)
// for 0.5-second instant settlement, completely idempotent with Route A (official Alipay API).
func (e *Engine) IngestAppPushNotification(ctx context.Context, accountID int64, amountRaw string, transTime int64, rawTitle string) (*model.Order, error) {
	cents, err := model.ParseCNYToCents(amountRaw)
	if err != nil {
		return nil, err
	}
	if transTime <= 0 {
		transTime = time.Now().Unix()
	}
	// Bucket key per 10 seconds + amount to prevent duplicate push bursts while allowing API bill to record its own ali: key
	bill := &model.AlipayBill{
		AccountID:     accountID,
		BillKey:       fmt.Sprintf("push:%d:%d:%d", accountID, cents, transTime/10),
		AlipayOrderNo: fmt.Sprintf("PUSH_%d", transTime),
		AmountCents:   cents,
		Direction:     "收入",
		OtherAccount:  "App通知推送",
		TransMemo:     strings.TrimSpace(rawTitle),
		TransType:     "AppPush",
		TransTime:     transTime,
		TransTimeRaw:  time.Unix(transTime, 0).In(alipay.AsiaShanghai()).Format("2006-01-02 15:04:05"),
	}
	_, matched, err := e.store.IngestBillAndMatch(ctx, bill, int64(e.cfg.LateMatchGrace.Seconds()))
	if err != nil {
		return nil, err
	}
	if matched != nil {
		go e.DispatchNotify(context.Background(), matched)
	}
	return matched, nil
}

// --- Reliable Upstream Webhook Delivery (Exponential Backoff) ---

var notifyBackoffSchedule = []time.Duration{
	5 * time.Second,
	15 * time.Second,
	30 * time.Second,
	60 * time.Second,
	3 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
}

// DispatchNotify delivers the EasyPay-compatible GET callback to the merchant's notify_url.
// Crucial compatibility guarantee verified against BOTH new-api and sub2api:
// - Carries ONLY standard EasyPay allowed keys (pid, trade_no, out_trade_no, type, name, money, param, trade_status, sign, sign_type).
// - Uses `order.RealMoney` (exact paid CNY, e.g. "100.01") in both callback `money` AND `api.php?act=order` query `money`!
//   Why?
//   * In new-api (`api_php` mode): `EpayPaymentDifference` accepts `expected <= money < expected + 1.00` AND requires `queryDiff == callbackDiff`!
//   * In sub2api (`EasyPay`): `validateSettlementAmount` accepts `expected <= money < expected + 1.00` AND credits the exact surcharge difference!
//   * If floating steps are 0 (original price), `RealMoney == BaseMoney` ("100.00"), which ALSO passes `POST /api/pay/query` exact check!
func (e *Engine) DispatchNotify(ctx context.Context, order *model.Order) error {
	if order == nil || order.Status != model.OrderStatusPaid {
		return errors.New("order is not paid")
	}
	merchant, err := e.store.GetMerchantByPID(ctx, order.PID)
	if err != nil {
		_ = e.store.UpdateNotifyResult(ctx, order.ID, false, "merchant not found: "+err.Error(), 0, true)
		return err
	}

	order.PopulateMoneyStrings()
	q := crypto.BuildSignedCallbackQuery(
		order.PID, order.TradeNo, order.OutTradeNo, order.PayType,
		order.ProductName, order.RealMoney, order.Param, merchant.MerchantKey,
	)

	targetURL, err := appendQueryToURL(order.NotifyURL, q)
	if err != nil {
		_ = e.store.UpdateNotifyResult(ctx, order.ID, false, "invalid notify_url: "+err.Error(), 0, true)
		return err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "LitePay-Webhook/1.0")

	noRedirectClient := *e.httpClient
	noRedirectClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := noRedirectClient.Do(req)
	var deliveryErr error
	if err != nil {
		deliveryErr = err
	} else {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		trimmed := strings.ToLower(strings.TrimSpace(string(body)))
		if resp.StatusCode >= 200 && resp.StatusCode < 300 && strings.HasPrefix(trimmed, "success") {
			_ = e.store.UpdateNotifyResult(ctx, order.ID, true, "", 0, false)
			slog.Info("webhook notify succeeded", "trade_no", order.TradeNo, "out_trade_no", order.OutTradeNo)
			return nil
		}
		deliveryErr = fmt.Errorf("HTTP %d body=%q", resp.StatusCode, truncateStr(strings.TrimSpace(string(body)), 120))
	}

	attempt := order.NotifyCount
	if attempt >= len(notifyBackoffSchedule) {
		_ = e.store.UpdateNotifyResult(ctx, order.ID, false, deliveryErr.Error(), 0, true)
		e.sendAlert(ctx, fmt.Sprintf("[LitePay 回调告警] 订单 %s (%s, ¥%s) 回调多次失败: %v",
			order.TradeNo, order.OutTradeNo, order.RealMoney, deliveryErr))
		return deliveryErr
	}
	nextAt := time.Now().Add(notifyBackoffSchedule[attempt]).Unix()
	_ = e.store.UpdateNotifyResult(ctx, order.ID, false, deliveryErr.Error(), nextAt, false)
	slog.Warn("webhook notify failed, scheduled retry",
		"trade_no", order.TradeNo, "attempt", attempt+1, "err", deliveryErr)
	return deliveryErr
}

// BuildSignedReturnURL constructs the browser redirect URL back to the merchant after payment succeeds.
func (e *Engine) BuildSignedReturnURL(ctx context.Context, order *model.Order) string {
	if order == nil || strings.TrimSpace(order.ReturnURL) == "" {
		return ""
	}
	merchant, err := e.store.GetMerchantByPID(ctx, order.PID)
	if err != nil {
		return order.ReturnURL
	}
	order.PopulateMoneyStrings()
	q := crypto.BuildSignedCallbackQuery(
		order.PID, order.TradeNo, order.OutTradeNo, order.PayType,
		order.ProductName, order.RealMoney, order.Param, merchant.MerchantKey,
	)
	u, err := appendQueryToURL(order.ReturnURL, q)
	if err != nil {
		return order.ReturnURL
	}
	return u
}

func appendQueryToURL(rawURL string, extra url.Values) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", err
	}
	existing := u.Query()
	for k, vals := range extra {
		if len(vals) > 0 {
			existing.Set(k, vals[0])
		}
	}
	u.RawQuery = existing.Encode()
	return u.String(), nil
}

func (e *Engine) sendAlert(ctx context.Context, text string) {
	webhook := strings.TrimSpace(e.cfg.AlertWebhookURL)
	if webhook == "" {
		webhook = strings.TrimSpace(e.store.GetSetting("alert_webhook_url", ""))
	}
	if webhook == "" {
		return
	}
	payload, _ := json.Marshal(map[string]string{
		"text":    text,
		"content": text,
		"title":   "LitePay 告警",
		"body":    text,
	})
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, webhook, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.httpClient.Do(req)
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
