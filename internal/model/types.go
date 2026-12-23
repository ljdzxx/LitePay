package model

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	OrderStatusPending  = 0
	OrderStatusPaid     = 1
	OrderStatusExpired  = 2
	OrderStatusRefunded = 3
)

const (
	NotifyStatusNone      = 0
	NotifyStatusSuccess   = 1
	NotifyStatusRetrying  = 2
	NotifyStatusExhausted = 3
)

const (
	HealthUnknown  = "unknown"
	HealthHealthy  = "healthy"
	HealthDegraded = "degraded"
	HealthTripped  = "tripped"
)

const (
	BillMatchMatched   = "matched"
	BillMatchUnmatched = "unmatched"
	BillMatchIgnored   = "ignored"
)

type Merchant struct {
	ID          int64  `json:"id"`
	PID         string `json:"pid"`
	Name        string `json:"name"`
	MerchantKey string `json:"merchant_key,omitempty"`
	HasKey      bool   `json:"has_key"`
	Enabled     bool   `json:"enabled"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

type AlipayAccount struct {
	ID              int64             `json:"id"`
	Name            string            `json:"name"`
	AlipayUID       string            `json:"alipay_uid"`
	QRCodeURL       string            `json:"qrcode_url"`
	FixedQRCodes    map[string]string `json:"fixed_qrcodes"` // optional: {"100.00":"https://qr.alipay.com/..."}
	AppID           string            `json:"app_id"`
	AppPrivateKey   string            `json:"app_private_key,omitempty"`
	HasPrivateKey   bool              `json:"has_private_key"`
	AlipayPublicKey string            `json:"alipay_public_key,omitempty"`
	HasPublicKey    bool              `json:"has_public_key"`
	AppAuthToken    string            `json:"app_auth_token,omitempty"`
	PushSecret      string            `json:"push_secret,omitempty"`
	HasPushSecret   bool              `json:"has_push_secret"`

	// Scheduling & Risk rules
	Enabled              bool   `json:"enabled"`
	Weight               int    `json:"weight"`
	SortOrder            int    `json:"sort_order"`
	MinAmountCents       int64  `json:"min_amount_cents"`
	MaxAmountCents       int64  `json:"max_amount_cents"`
	WindowMinutes        int    `json:"window_minutes"`
	WindowMaxCount       int    `json:"window_max_count"`
	WindowMaxAmountCents int64  `json:"window_max_amount_cents"`
	WindowStatMode       string `json:"window_stat_mode"` // "paid" or "all"
	DailyMaxAmountCents  int64  `json:"daily_max_amount_cents"`
	DailyMaxCount        int    `json:"daily_max_count"`
	ActiveStartHHMM      string `json:"active_start_hhmm"` // e.g. "08:00" or ""
	ActiveEndHHMM        string `json:"active_end_hhmm"`   // e.g. "23:30" or ""
	Remark               string `json:"remark"`

	// Runtime health & stats
	HealthStatus        string `json:"health_status"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	LastCheckAt         int64  `json:"last_check_at"`
	LastSuccessAt       int64  `json:"last_success_at"`
	LastError           string `json:"last_error"`
	PollCount           int64  `json:"poll_count"`
	TodayPaidCents      int64  `json:"today_paid_cents"`
	TodayPaidCount      int    `json:"today_paid_count"`
	ActiveLockCount     int    `json:"active_lock_count"`
	CreatedAt           int64  `json:"created_at"`
	UpdatedAt           int64  `json:"updated_at"`
}

type Order struct {
	ID              int64  `json:"id"`
	TradeNo         string `json:"trade_no"`
	PID             string `json:"pid"`
	OutTradeNo      string `json:"out_trade_no"`
	AccountID       int64  `json:"account_id"`
	AccountName     string `json:"account_name"`
	PayType         string `json:"pay_type"`
	ProductName     string `json:"product_name"`
	Param           string `json:"param"`
	BaseMoneyCents  int64  `json:"base_money_cents"`
	RealMoneyCents  int64  `json:"real_money_cents"`
	FloatCents      int64  `json:"float_cents"`
	BaseMoney       string `json:"base_money"`
	RealMoney       string `json:"real_money"`
	QRCodeURL       string `json:"qrcode_url"`
	Status          int    `json:"status"`
	LockActive      int    `json:"lock_active"`
	AlipayOrderNo   string `json:"alipay_order_no"`
	BuyerAccount    string `json:"buyer_account"`
	NotifyURL       string `json:"notify_url"`
	ReturnURL       string `json:"return_url"`
	ClientIP        string `json:"client_ip"`
	NotifyStatus    int    `json:"notify_status"`
	NotifyCount     int    `json:"notify_count"`
	NextNotifyAt    int64  `json:"next_notify_at"`
	LastNotifyError string `json:"last_notify_error"`
	MatchSource     string `json:"match_source"`
	CreatedAt       int64  `json:"created_at"`
	ExpireAt        int64  `json:"expire_at"`
	PaidAt          int64  `json:"paid_at"`
}

func (o *Order) PopulateMoneyStrings() {
	if o == nil {
		return
	}
	o.BaseMoney = FormatCents(o.BaseMoneyCents)
	o.RealMoney = FormatCents(o.RealMoneyCents)
}

type AlipayBill struct {
	ID             int64  `json:"id"`
	AccountID      int64  `json:"account_id"`
	AccountName    string `json:"account_name"`
	BillKey        string `json:"bill_key"`
	AlipayOrderNo  string `json:"alipay_order_no"`
	AmountCents    int64  `json:"amount_cents"`
	Amount         string `json:"amount"`
	Direction      string `json:"direction"`
	OtherAccount   string `json:"other_account"`
	TransMemo      string `json:"trans_memo"`
	TransType      string `json:"trans_type"`
	TransTime      int64  `json:"trans_time"`
	TransTimeRaw   string `json:"trans_time_raw"`
	MatchStatus    string `json:"match_status"`
	MatchedTradeNo string `json:"matched_trade_no"`
	CreatedAt      int64  `json:"created_at"`
}

// FormatCents formats integer cents (e.g. 10001) to "100.01".
func FormatCents(cents int64) string {
	neg := cents < 0
	if neg {
		cents = -cents
	}
	yuan := cents / 100
	rem := cents % 100
	if neg {
		return fmt.Sprintf("-%d.%02d", yuan, rem)
	}
	return fmt.Sprintf("%d.%02d", yuan, rem)
}

// ParseCNYToCents strictly parses a positive CNY string (up to 2 decimal places) into integer cents.
func ParseCNYToCents(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 16 || strings.ContainsAny(s, "eE+-") {
		return 0, fmt.Errorf("invalid money format: %q", raw)
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, fmt.Errorf("invalid money format: %q", raw)
	}
	yuanStr := parts[0]
	if yuanStr == "" {
		return 0, fmt.Errorf("invalid money format: %q", raw)
	}
	yuan, err := strconv.ParseInt(yuanStr, 10, 64)
	if err != nil || yuan < 0 || yuan > 10_000_000 {
		return 0, fmt.Errorf("money out of range: %q", raw)
	}
	var frac int64
	if len(parts) == 2 {
		f := parts[1]
		if len(f) == 0 || len(f) > 2 {
			return 0, fmt.Errorf("money supports at most 2 decimals: %q", raw)
		}
		if len(f) == 1 {
			f += "0"
		}
		frac, err = strconv.ParseInt(f, 10, 64)
		if err != nil || frac < 0 || frac >= 100 {
			return 0, fmt.Errorf("invalid money fraction: %q", raw)
		}
	}
	if yuan > (math.MaxInt64-frac)/100 {
		return 0, fmt.Errorf("money overflow")
	}
	total := yuan*100 + frac
	if total <= 0 {
		return 0, fmt.Errorf("money must be greater than 0")
	}
	return total, nil
}
