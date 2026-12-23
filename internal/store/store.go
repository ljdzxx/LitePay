package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"litepay/internal/crypto"
	"litepay/internal/model"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound     = errors.New("record not found")
	ErrSlotOccupied = errors.New("amount slot occupied")
	ErrAlreadyPaid  = errors.New("order already paid")
)

type Store struct {
	db        *sql.DB
	secretKey string
	writeMu   sync.Mutex
}

func Open(dbPath, secretKey string) (*Store, error) {
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}
	dsn := dbPath
	if !strings.Contains(dsn, "?") && dsn != ":memory:" {
		dsn = "file:" + filepath.ToSlash(dbPath) + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if dbPath == ":memory:" {
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(4)
	}
	s := &Store{db: db, secretKey: secretKey}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) migrate() error {
	stmts := []string{
		`PRAGMA journal_mode = WAL;`,
		`PRAGMA busy_timeout = 10000;`,
		`CREATE TABLE IF NOT EXISTS system_settings (
			k TEXT PRIMARY KEY,
			v TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS merchants (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			pid TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			merchant_key TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS alipay_accounts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			alipay_uid TEXT NOT NULL DEFAULT '',
			qrcode_url TEXT NOT NULL,
			fixed_qrcodes_json TEXT NOT NULL DEFAULT '{}',
			app_id TEXT NOT NULL DEFAULT '',
			app_private_key TEXT NOT NULL DEFAULT '',
			alipay_public_key TEXT NOT NULL DEFAULT '',
			app_auth_token TEXT NOT NULL DEFAULT '',
			push_secret TEXT NOT NULL DEFAULT '',
			enabled INTEGER NOT NULL DEFAULT 1,
			weight INTEGER NOT NULL DEFAULT 50,
			sort_order INTEGER NOT NULL DEFAULT 50,
			min_amount_cents INTEGER NOT NULL DEFAULT 0,
			max_amount_cents INTEGER NOT NULL DEFAULT 0,
			window_minutes INTEGER NOT NULL DEFAULT 0,
			window_max_count INTEGER NOT NULL DEFAULT 0,
			window_max_amount_cents INTEGER NOT NULL DEFAULT 0,
			window_stat_mode TEXT NOT NULL DEFAULT 'paid',
			daily_max_amount_cents INTEGER NOT NULL DEFAULT 0,
			daily_max_count INTEGER NOT NULL DEFAULT 0,
			active_start_hhmm TEXT NOT NULL DEFAULT '',
			active_end_hhmm TEXT NOT NULL DEFAULT '',
			remark TEXT NOT NULL DEFAULT '',
			health_status TEXT NOT NULL DEFAULT 'unknown',
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			last_check_at INTEGER NOT NULL DEFAULT 0,
			last_success_at INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT '',
			poll_count INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS orders (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			trade_no TEXT NOT NULL UNIQUE,
			pid TEXT NOT NULL,
			out_trade_no TEXT NOT NULL,
			account_id INTEGER NOT NULL,
			account_name TEXT NOT NULL,
			pay_type TEXT NOT NULL DEFAULT 'alipay',
			product_name TEXT NOT NULL DEFAULT 'product',
			param TEXT NOT NULL DEFAULT '',
			base_money_cents INTEGER NOT NULL,
			real_money_cents INTEGER NOT NULL,
			float_cents INTEGER NOT NULL DEFAULT 0,
			qrcode_url TEXT NOT NULL,
			status INTEGER NOT NULL DEFAULT 0,
			lock_active INTEGER,
			alipay_order_no TEXT NOT NULL DEFAULT '',
			buyer_account TEXT NOT NULL DEFAULT '',
			notify_url TEXT NOT NULL,
			return_url TEXT NOT NULL DEFAULT '',
			client_ip TEXT NOT NULL DEFAULT '',
			notify_status INTEGER NOT NULL DEFAULT 0,
			notify_count INTEGER NOT NULL DEFAULT 0,
			next_notify_at INTEGER NOT NULL DEFAULT 0,
			last_notify_error TEXT NOT NULL DEFAULT '',
			match_source TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			expire_at INTEGER NOT NULL,
			paid_at INTEGER NOT NULL DEFAULT 0
		);`,
		// Core First-Principles Atomic Amount Lock:
		// SQLite allows multiple NULLs in a UNIQUE index!
		// When an order is active (pending), lock_active = 1 => (account_id, real_money_cents, 1) is strictly unique!
		// When paid/expired/refunded, lock_active = NULL => slot is atomically released while preserving full order history forever!
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_active_amount_lock ON orders(account_id, real_money_cents, lock_active);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_pid_out_trade_no ON orders(pid, out_trade_no);`,
		`CREATE INDEX IF NOT EXISTS idx_orders_out_trade_no ON orders(out_trade_no);`,
		`CREATE INDEX IF NOT EXISTS idx_orders_status_expire ON orders(status, expire_at);`,
		`CREATE INDEX IF NOT EXISTS idx_orders_account_created ON orders(account_id, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_orders_notify_retry ON orders(status, notify_status, next_notify_at);`,
		`CREATE TABLE IF NOT EXISTS alipay_bills (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id INTEGER NOT NULL,
			bill_key TEXT NOT NULL,
			alipay_order_no TEXT NOT NULL DEFAULT '',
			amount_cents INTEGER NOT NULL,
			direction TEXT NOT NULL DEFAULT '',
			other_account TEXT NOT NULL DEFAULT '',
			trans_memo TEXT NOT NULL DEFAULT '',
			trans_type TEXT NOT NULL DEFAULT '',
			trans_time INTEGER NOT NULL,
			trans_time_raw TEXT NOT NULL DEFAULT '',
			match_status TEXT NOT NULL DEFAULT 'unmatched',
			matched_trade_no TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			UNIQUE(account_id, bill_key)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_bills_match_status ON alipay_bills(match_status, created_at DESC);`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate stmt failed: %w\nsql: %s", err, stmt)
		}
	}
	return nil
}

// EnsureBootstrapCredentials creates an initial admin token and default merchant (pid=1001) on first run if none exist.
func (s *Store) EnsureBootstrapCredentials(configuredAdminToken string) (adminToken string, bootstrapMerchant *model.Merchant, err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if configuredAdminToken != "" {
		adminToken = configuredAdminToken
	} else {
		err = s.db.QueryRow(`SELECT v FROM system_settings WHERE k = 'admin_token'`).Scan(&adminToken)
		if errors.Is(err, sql.ErrNoRows) || adminToken == "" {
			adminToken = randomHex(20)
			_, err = s.db.Exec(`INSERT OR REPLACE INTO system_settings(k, v) VALUES('admin_token', ?)`, adminToken)
			if err != nil {
				return "", nil, err
			}
		} else if err != nil {
			return "", nil, err
		}
	}

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(1) FROM merchants`).Scan(&count); err != nil {
		return "", nil, err
	}
	if count == 0 {
		now := time.Now().Unix()
		rawKey := randomHex(16)
		encKey, err := crypto.EncryptAtRest(rawKey, s.secretKey)
		if err != nil {
			return "", nil, err
		}
		res, err := s.db.Exec(
			`INSERT INTO merchants(pid, name, merchant_key, enabled, created_at, updated_at) VALUES(?, ?, ?, 1, ?, ?)`,
			"1001", "默认商户 (new-api / sub2api)", encKey, now, now,
		)
		if err != nil {
			return "", nil, err
		}
		id, _ := res.LastInsertId()
		bootstrapMerchant = &model.Merchant{
			ID: id, PID: "1001", Name: "默认商户 (new-api / sub2api)",
			MerchantKey: rawKey, HasKey: true, Enabled: true, CreatedAt: now, UpdatedAt: now,
		}
	}
	return adminToken, bootstrapMerchant, nil
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Store) GetSetting(key, def string) string {
	var v string
	if err := s.db.QueryRow(`SELECT v FROM system_settings WHERE k = ?`, key).Scan(&v); err != nil {
		return def
	}
	return v
}

func (s *Store) SetSetting(key, val string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.Exec(`INSERT OR REPLACE INTO system_settings(k, v) VALUES(?, ?)`, key, val)
	return err
}

// --- Merchants ---

func (s *Store) GetMerchantByPID(ctx context.Context, pid string) (*model.Merchant, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, pid, name, merchant_key, enabled, created_at, updated_at FROM merchants WHERE pid = ?`, strings.TrimSpace(pid))
	var m model.Merchant
	var encKey string
	var enabled int
	if err := row.Scan(&m.ID, &m.PID, &m.Name, &encKey, &enabled, &m.CreatedAt, &m.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	plainKey, err := crypto.DecryptAtRest(encKey, s.secretKey)
	if err != nil {
		return nil, err
	}
	m.MerchantKey = plainKey
	m.HasKey = plainKey != ""
	m.Enabled = enabled == 1
	return &m, nil
}

func (s *Store) ListMerchants(ctx context.Context, includeKeys bool) ([]model.Merchant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, pid, name, merchant_key, enabled, created_at, updated_at FROM merchants ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Merchant
	for rows.Next() {
		var m model.Merchant
		var encKey string
		var enabled int
		if err := rows.Scan(&m.ID, &m.PID, &m.Name, &encKey, &enabled, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, err
		}
		plainKey, err := crypto.DecryptAtRest(encKey, s.secretKey)
		if err != nil {
			return nil, err
		}
		m.HasKey = plainKey != ""
		if includeKeys {
			m.MerchantKey = plainKey
		}
		m.Enabled = enabled == 1
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) SaveMerchant(ctx context.Context, m *model.Merchant) (*model.Merchant, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().Unix()
	m.PID = strings.TrimSpace(m.PID)
	m.Name = strings.TrimSpace(m.Name)
	m.MerchantKey = strings.TrimSpace(m.MerchantKey)
	if m.PID == "" || m.Name == "" {
		return nil, errors.New("pid and name are required")
	}
	enabled := 0
	if m.Enabled {
		enabled = 1
	}

	if m.ID == 0 {
		if m.MerchantKey == "" {
			m.MerchantKey = randomHex(16)
		}
		encKey, err := crypto.EncryptAtRest(m.MerchantKey, s.secretKey)
		if err != nil {
			return nil, err
		}
		res, err := s.db.ExecContext(ctx,
			`INSERT INTO merchants(pid, name, merchant_key, enabled, created_at, updated_at) VALUES(?, ?, ?, ?, ?, ?)`,
			m.PID, m.Name, encKey, enabled, now, now,
		)
		if err != nil {
			return nil, err
		}
		m.ID, _ = res.LastInsertId()
		m.HasKey = true
		m.CreatedAt = now
		m.UpdatedAt = now
		return m, nil
	}

	var storedKey string
	if err := s.db.QueryRowContext(ctx, `SELECT merchant_key FROM merchants WHERE id = ?`, m.ID).Scan(&storedKey); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if m.MerchantKey != "" {
		var err error
		storedKey, err = crypto.EncryptAtRest(m.MerchantKey, s.secretKey)
		if err != nil {
			return nil, err
		}
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE merchants SET pid = ?, name = ?, merchant_key = ?, enabled = ?, updated_at = ? WHERE id = ?`,
		m.PID, m.Name, storedKey, enabled, now, m.ID,
	)
	if err != nil {
		return nil, err
	}
	m.UpdatedAt = now
	m.HasKey = true
	return m, nil
}

func (s *Store) RotateMerchantKey(ctx context.Context, id int64) (string, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	newKey := randomHex(16)
	encKey, err := crypto.EncryptAtRest(newKey, s.secretKey)
	if err != nil {
		return "", err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE merchants SET merchant_key = ?, updated_at = ? WHERE id = ?`, encKey, time.Now().Unix(), id)
	if err != nil {
		return "", err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return "", ErrNotFound
	}
	return newKey, nil
}

// --- Alipay Accounts ---

const accountColumns = `
	id, name, alipay_uid, qrcode_url, fixed_qrcodes_json,
	app_id, app_private_key, alipay_public_key, app_auth_token, push_secret,
	enabled, weight, sort_order, min_amount_cents, max_amount_cents,
	window_minutes, window_max_count, window_max_amount_cents, window_stat_mode,
	daily_max_amount_cents, daily_max_count, active_start_hhmm, active_end_hhmm, remark,
	health_status, consecutive_failures, last_check_at, last_success_at, last_error, poll_count,
	created_at, updated_at
`

func (s *Store) scanAccount(scanner interface{ Scan(dest ...any) error }, includeSecrets bool) (*model.AlipayAccount, error) {
	var a model.AlipayAccount
	var fixedJSON, encPriv, encPub, encAuth, encPush string
	var enabled int
	err := scanner.Scan(
		&a.ID, &a.Name, &a.AlipayUID, &a.QRCodeURL, &fixedJSON,
		&a.AppID, &encPriv, &encPub, &encAuth, &encPush,
		&enabled, &a.Weight, &a.SortOrder, &a.MinAmountCents, &a.MaxAmountCents,
		&a.WindowMinutes, &a.WindowMaxCount, &a.WindowMaxAmountCents, &a.WindowStatMode,
		&a.DailyMaxAmountCents, &a.DailyMaxCount, &a.ActiveStartHHMM, &a.ActiveEndHHMM, &a.Remark,
		&a.HealthStatus, &a.ConsecutiveFailures, &a.LastCheckAt, &a.LastSuccessAt, &a.LastError, &a.PollCount,
		&a.CreatedAt, &a.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	a.Enabled = enabled == 1
	a.FixedQRCodes = make(map[string]string)
	if fixedJSON != "" {
		_ = json.Unmarshal([]byte(fixedJSON), &a.FixedQRCodes)
	}
	priv, err := crypto.DecryptAtRest(encPriv, s.secretKey)
	if err != nil {
		return nil, err
	}
	pub, err := crypto.DecryptAtRest(encPub, s.secretKey)
	if err != nil {
		return nil, err
	}
	authTok, err := crypto.DecryptAtRest(encAuth, s.secretKey)
	if err != nil {
		return nil, err
	}
	pushSec, err := crypto.DecryptAtRest(encPush, s.secretKey)
	if err != nil {
		return nil, err
	}
	a.HasPrivateKey = strings.TrimSpace(priv) != ""
	a.HasPublicKey = strings.TrimSpace(pub) != ""
	a.HasPushSecret = strings.TrimSpace(pushSec) != ""
	if includeSecrets {
		a.AppPrivateKey = priv
		a.AlipayPublicKey = pub
		a.AppAuthToken = authTok
		a.PushSecret = pushSec
	}
	return &a, nil
}

func (s *Store) GetAccount(ctx context.Context, id int64, includeSecrets bool) (*model.AlipayAccount, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM alipay_accounts WHERE id = ?`, id)
	acc, err := s.scanAccount(row, includeSecrets)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.populateAccountLiveStats(ctx, acc)
	return acc, nil
}

func (s *Store) ListAccounts(ctx context.Context, onlyEnabled bool, includeSecrets bool) ([]model.AlipayAccount, error) {
	q := `SELECT ` + accountColumns + ` FROM alipay_accounts`
	if onlyEnabled {
		q += ` WHERE enabled = 1`
	}
	q += ` ORDER BY sort_order DESC, id ASC`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	var list []model.AlipayAccount
	for rows.Next() {
		acc, err := s.scanAccount(rows, includeSecrets)
		if err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, *acc)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for i := range list {
		s.populateAccountLiveStats(ctx, &list[i])
	}
	return list, nil
}

func (s *Store) populateAccountLiveStats(ctx context.Context, a *model.AlipayAccount) {
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	_ = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(real_money_cents), 0), COUNT(1) FROM orders WHERE account_id = ? AND status = ? AND created_at >= ?`,
		a.ID, model.OrderStatusPaid, dayStart,
	).Scan(&a.TodayPaidCents, &a.TodayPaidCount)
	_ = s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM orders WHERE account_id = ? AND lock_active = 1 AND expire_at > ?`,
		a.ID, now.Unix(),
	).Scan(&a.ActiveLockCount)
}

func (s *Store) SaveAccount(ctx context.Context, in *model.AlipayAccount) (*model.AlipayAccount, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().Unix()
	in.Name = strings.TrimSpace(in.Name)
	in.AlipayUID = strings.TrimSpace(in.AlipayUID)
	in.QRCodeURL = strings.TrimSpace(in.QRCodeURL)
	in.AppID = strings.TrimSpace(in.AppID)
	in.WindowStatMode = strings.TrimSpace(in.WindowStatMode)
	if in.WindowStatMode != "all" {
		in.WindowStatMode = "paid"
	}
	if in.Weight <= 0 {
		in.Weight = 50
	}
	if in.Name == "" || in.QRCodeURL == "" {
		return nil, errors.New("通道名称与收款码地址不能为空")
	}
	fixedBytes := []byte("{}")
	if len(in.FixedQRCodes) > 0 {
		var err error
		fixedBytes, err = json.Marshal(in.FixedQRCodes)
		if err != nil {
			return nil, err
		}
	}
	enabled := 0
	if in.Enabled {
		enabled = 1
	}

	if in.ID == 0 {
		encPriv, err := crypto.EncryptAtRest(strings.TrimSpace(in.AppPrivateKey), s.secretKey)
		if err != nil {
			return nil, err
		}
		encPub, err := crypto.EncryptAtRest(strings.TrimSpace(in.AlipayPublicKey), s.secretKey)
		if err != nil {
			return nil, err
		}
		encAuth, err := crypto.EncryptAtRest(strings.TrimSpace(in.AppAuthToken), s.secretKey)
		if err != nil {
			return nil, err
		}
		pushSec := strings.TrimSpace(in.PushSecret)
		if pushSec == "" {
			pushSec = randomHex(16)
		}
		encPush, err := crypto.EncryptAtRest(pushSec, s.secretKey)
		if err != nil {
			return nil, err
		}
		res, err := s.db.ExecContext(ctx, `
			INSERT INTO alipay_accounts(
				name, alipay_uid, qrcode_url, fixed_qrcodes_json,
				app_id, app_private_key, alipay_public_key, app_auth_token, push_secret,
				enabled, weight, sort_order, min_amount_cents, max_amount_cents,
				window_minutes, window_max_count, window_max_amount_cents, window_stat_mode,
				daily_max_amount_cents, daily_max_count, active_start_hhmm, active_end_hhmm, remark,
				health_status, created_at, updated_at
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			in.Name, in.AlipayUID, in.QRCodeURL, string(fixedBytes),
			in.AppID, encPriv, encPub, encAuth, encPush,
			enabled, in.Weight, in.SortOrder, in.MinAmountCents, in.MaxAmountCents,
			in.WindowMinutes, in.WindowMaxCount, in.WindowMaxAmountCents, in.WindowStatMode,
			in.DailyMaxAmountCents, in.DailyMaxCount, strings.TrimSpace(in.ActiveStartHHMM), strings.TrimSpace(in.ActiveEndHHMM), strings.TrimSpace(in.Remark),
			model.HealthUnknown, now, now,
		)
		if err != nil {
			return nil, err
		}
		id, _ := res.LastInsertId()
		in.ID = id
		in.CreatedAt = now
		in.UpdatedAt = now
		in.HasPrivateKey = strings.TrimSpace(in.AppPrivateKey) != ""
		in.HasPublicKey = strings.TrimSpace(in.AlipayPublicKey) != ""
		in.HasPushSecret = true
		in.AppPrivateKey = ""
		in.AlipayPublicKey = ""
		return in, nil
	}

	var curPriv, curPub, curAuth, curPush string
	err := s.db.QueryRowContext(ctx,
		`SELECT app_private_key, alipay_public_key, app_auth_token, push_secret FROM alipay_accounts WHERE id = ?`, in.ID,
	).Scan(&curPriv, &curPub, &curAuth, &curPush)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.AppPrivateKey) != "" {
		curPriv, err = crypto.EncryptAtRest(strings.TrimSpace(in.AppPrivateKey), s.secretKey)
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(in.AlipayPublicKey) != "" {
		curPub, err = crypto.EncryptAtRest(strings.TrimSpace(in.AlipayPublicKey), s.secretKey)
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(in.AppAuthToken) != "" {
		curAuth, err = crypto.EncryptAtRest(strings.TrimSpace(in.AppAuthToken), s.secretKey)
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(in.PushSecret) != "" {
		curPush, err = crypto.EncryptAtRest(strings.TrimSpace(in.PushSecret), s.secretKey)
		if err != nil {
			return nil, err
		}
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE alipay_accounts SET
			name=?, alipay_uid=?, qrcode_url=?, fixed_qrcodes_json=?,
			app_id=?, app_private_key=?, alipay_public_key=?, app_auth_token=?, push_secret=?,
			enabled=?, weight=?, sort_order=?, min_amount_cents=?, max_amount_cents=?,
			window_minutes=?, window_max_count=?, window_max_amount_cents=?, window_stat_mode=?,
			daily_max_amount_cents=?, daily_max_count=?, active_start_hhmm=?, active_end_hhmm=?, remark=?,
			updated_at=?
		WHERE id=?`,
		in.Name, in.AlipayUID, in.QRCodeURL, string(fixedBytes),
		in.AppID, curPriv, curPub, curAuth, curPush,
		enabled, in.Weight, in.SortOrder, in.MinAmountCents, in.MaxAmountCents,
		in.WindowMinutes, in.WindowMaxCount, in.WindowMaxAmountCents, in.WindowStatMode,
		in.DailyMaxAmountCents, in.DailyMaxCount, strings.TrimSpace(in.ActiveStartHHMM), strings.TrimSpace(in.ActiveEndHHMM), strings.TrimSpace(in.Remark),
		now, in.ID,
	)
	if err != nil {
		return nil, err
	}
	in.AppPrivateKey = ""
	in.AlipayPublicKey = ""
	return in, nil
}

func (s *Store) SetAccountEnabled(ctx context.Context, id int64, enabled bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	val := 0
	if enabled {
		val = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE alipay_accounts SET enabled = ?, updated_at = ? WHERE id = ?`, val, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteAccount(ctx context.Context, id int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var active int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM orders WHERE account_id = ? AND lock_active = 1`, id).Scan(&active); err != nil {
		return err
	}
	if active > 0 {
		return errors.New("该通道仍有等待支付中的锁定订单，请先停用并等待在途订单结束")
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM alipay_accounts WHERE id = ?`, id)
	return err
}

func (s *Store) UpdateAccountHealth(ctx context.Context, id int64, healthy bool, errMsg string, failThreshold int) (trippedNow bool, err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().Unix()
	if healthy {
		_, err = s.db.ExecContext(ctx, `
			UPDATE alipay_accounts
			SET health_status = ?, consecutive_failures = 0, last_check_at = ?, last_success_at = ?, last_error = ''
			WHERE id = ?`,
			model.HealthHealthy, now, now, id,
		)
		return false, err
	}

	var prevStatus string
	var prevFails int
	if err := s.db.QueryRowContext(ctx, `SELECT health_status, consecutive_failures FROM alipay_accounts WHERE id = ?`, id).Scan(&prevStatus, &prevFails); err != nil {
		return false, err
	}
	fails := prevFails + 1
	newStatus := model.HealthDegraded
	if fails >= failThreshold {
		newStatus = model.HealthTripped
	}
	if len(errMsg) > 500 {
		errMsg = errMsg[:500]
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE alipay_accounts
		SET health_status = ?, consecutive_failures = ?, last_check_at = ?, last_error = ?
		WHERE id = ?`,
		newStatus, fails, now, errMsg, id,
	)
	return prevStatus != model.HealthTripped && newStatus == model.HealthTripped, err
}

func (s *Store) IncrementAccountPollCount(ctx context.Context, id int64) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = s.db.ExecContext(ctx, `UPDATE alipay_accounts SET poll_count = poll_count + 1 WHERE id = ?`, id)
}

// AccountWindowStats queries short-window & daily totals for risk rule filtering.
func (s *Store) AccountWindowStats(ctx context.Context, accountID int64, windowMinutes int, statMode string, now time.Time) (winCount int, winCents int64, dayCount int, dayCents int64, err error) {
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(1), COALESCE(SUM(real_money_cents), 0) FROM orders WHERE account_id = ? AND status = ? AND created_at >= ?`,
		accountID, model.OrderStatusPaid, dayStart,
	).Scan(&dayCount, &dayCents)
	if err != nil {
		return
	}
	if windowMinutes > 0 {
		winStart := now.Add(-time.Duration(windowMinutes) * time.Minute).Unix()
		q := `SELECT COUNT(1), COALESCE(SUM(real_money_cents), 0) FROM orders WHERE account_id = ? AND created_at >= ?`
		if statMode != "all" {
			q += fmt.Sprintf(" AND status = %d", model.OrderStatusPaid)
		}
		err = s.db.QueryRowContext(ctx, q, accountID, winStart).Scan(&winCount, &winCents)
	}
	return
}

// --- Orders & Atomic Amount Lock ---

const orderColumns = `
	id, trade_no, pid, out_trade_no, account_id, account_name,
	pay_type, product_name, param, base_money_cents, real_money_cents, float_cents,
	qrcode_url, status, COALESCE(lock_active, 0), alipay_order_no, buyer_account,
	notify_url, return_url, client_ip, notify_status, notify_count, next_notify_at,
	last_notify_error, match_source, created_at, expire_at, paid_at
`

func scanOrder(scanner interface{ Scan(dest ...any) error }) (*model.Order, error) {
	var o model.Order
	err := scanner.Scan(
		&o.ID, &o.TradeNo, &o.PID, &o.OutTradeNo, &o.AccountID, &o.AccountName,
		&o.PayType, &o.ProductName, &o.Param, &o.BaseMoneyCents, &o.RealMoneyCents, &o.FloatCents,
		&o.QRCodeURL, &o.Status, &o.LockActive, &o.AlipayOrderNo, &o.BuyerAccount,
		&o.NotifyURL, &o.ReturnURL, &o.ClientIP, &o.NotifyStatus, &o.NotifyCount, &o.NextNotifyAt,
		&o.LastNotifyError, &o.MatchSource, &o.CreatedAt, &o.ExpireAt, &o.PaidAt,
	)
	if err != nil {
		return nil, err
	}
	o.PopulateMoneyStrings()
	return &o, nil
}

// ReleaseExpiredLocks atomically marks timed-out pending orders as expired and clears lock_active = NULL.
func (s *Store) ReleaseExpiredLocks(ctx context.Context, nowUnix int64) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.db.ExecContext(ctx,
		`UPDATE orders SET status = ?, lock_active = NULL WHERE status = ? AND expire_at <= ?`,
		model.OrderStatusExpired, model.OrderStatusPending, nowUnix,
	)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// GetOrderByPIDAndOutTradeNo retrieves an existing order for idempotent retries.
func (s *Store) GetOrderByPIDAndOutTradeNo(ctx context.Context, pid, outTradeNo string) (*model.Order, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+orderColumns+` FROM orders WHERE pid = ? AND out_trade_no = ?`, pid, outTradeNo)
	o, err := scanOrder(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return o, err
}

func (s *Store) GetOrderByTradeNo(ctx context.Context, tradeNo string) (*model.Order, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+orderColumns+` FROM orders WHERE trade_no = ?`, strings.TrimSpace(tradeNo))
	o, err := scanOrder(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return o, err
}

// TryCreateLockedOrder atomically expires stale locks and claims (account_id, real_money_cents, lock_active=1).
// Returns ErrSlotOccupied if another active order holds that exact (account_id, real_money_cents).
func (s *Store) TryCreateLockedOrder(ctx context.Context, o *model.Order) (*model.Order, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// First release any expired slot so an expired order never blocks a new lock.
	_, _ = tx.ExecContext(ctx,
		`UPDATE orders SET status = ?, lock_active = NULL WHERE status = ? AND expire_at <= ?`,
		model.OrderStatusExpired, model.OrderStatusPending, o.CreatedAt,
	)

	res, err := tx.ExecContext(ctx, `
		INSERT INTO orders(
			trade_no, pid, out_trade_no, account_id, account_name,
			pay_type, product_name, param, base_money_cents, real_money_cents, float_cents,
			qrcode_url, status, lock_active, notify_url, return_url, client_ip,
			created_at, expire_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?)`,
		o.TradeNo, o.PID, o.OutTradeNo, o.AccountID, o.AccountName,
		o.PayType, o.ProductName, o.Param, o.BaseMoneyCents, o.RealMoneyCents, o.FloatCents,
		o.QRCodeURL, model.OrderStatusPending, o.NotifyURL, o.ReturnURL, o.ClientIP,
		o.CreatedAt, o.ExpireAt,
	)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			if strings.Contains(err.Error(), "idx_orders_active_amount_lock") || strings.Contains(err.Error(), "orders.account_id, orders.real_money_cents") {
				return nil, ErrSlotOccupied
			}
		}
		return nil, err
	}
	o.ID, _ = res.LastInsertId()
	o.LockActive = 1
	o.PopulateMoneyStrings()
	_, _ = tx.ExecContext(ctx, `UPDATE alipay_accounts SET poll_count = poll_count + 1 WHERE id = ?`, o.AccountID)

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return o, nil
}

// ActivePendingWindowForAccount returns whether an account has any pending or recently expired (within grace) orders,
// and the earliest created_at timestamp needed for Alipay bill query.
func (s *Store) ActivePendingWindowForAccount(ctx context.Context, accountID int64, nowUnix int64, graceSec int64) (hasPending bool, earliestCreated int64, err error) {
	var cnt int
	var minTs int64
	err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(1), COALESCE(MIN(created_at), 0)
		FROM orders
		WHERE account_id = ?
		  AND status IN (?, ?)
		  AND paid_at = 0
		  AND expire_at >= ?`,
		accountID, model.OrderStatusPending, model.OrderStatusExpired, nowUnix-graceSec,
	).Scan(&cnt, &minTs)
	return cnt > 0, minTs, err
}

// IngestBillAndMatch records a raw Alipay bill item idempotently and attempts an atomic match
// against a single unambiguous order on (account_id, real_money_cents) whose [created_at-5s, expire_at+graceSec] covers transTime.
// If matched, marks the order paid, releases lock_active = NULL, and returns the matched order for immediate webhook notification.
func (s *Store) IngestBillAndMatch(ctx context.Context, bill *model.AlipayBill, graceSec int64) (inserted bool, matchedOrder *model.Order, err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().Unix()
	res, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO alipay_bills(
			account_id, bill_key, alipay_order_no, amount_cents, direction,
			other_account, trans_memo, trans_type, trans_time, trans_time_raw,
			match_status, matched_trade_no, created_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?)`,
		bill.AccountID, bill.BillKey, bill.AlipayOrderNo, bill.AmountCents, bill.Direction,
		bill.OtherAccount, bill.TransMemo, bill.TransType, bill.TransTime, bill.TransTimeRaw,
		model.BillMatchUnmatched, now,
	)
	if err != nil {
		return false, nil, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		// Bill already ingested previously
		return false, nil, tx.Commit()
	}
	billID, _ := res.LastInsertId()

	// Find candidate orders on this account with exact real_money_cents whose payment window covers bill.TransTime.
	// Priority 1: currently active pending order (status=0, lock_active=1) created before trans_time + 15s (clock skew tolerance).
	// Priority 2: recently expired order within graceSec (status=2) only if there is exactly 1 unambiguous candidate!
	rows, err := tx.QueryContext(ctx, `
		SELECT `+orderColumns+`
		FROM orders
		WHERE account_id = ?
		  AND real_money_cents = ?
		  AND status IN (?, ?)
		  AND paid_at = 0
		  AND created_at <= ?
		  AND expire_at >= ?
		ORDER BY status ASC, created_at DESC`,
		bill.AccountID, bill.AmountCents,
		model.OrderStatusPending, model.OrderStatusExpired,
		bill.TransTime+15,
		bill.TransTime-graceSec,
	)
	if err != nil {
		return true, nil, err
	}
	var candidates []*model.Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			rows.Close()
			return true, nil, err
		}
		candidates = append(candidates, o)
	}
	rows.Close()

	var chosen *model.Order
	// Filter active pending first
	var activeCandidates []*model.Order
	for _, c := range candidates {
		if c.Status == model.OrderStatusPending && c.LockActive == 1 {
			activeCandidates = append(activeCandidates, c)
		}
	}
	if len(activeCandidates) == 1 {
		chosen = activeCandidates[0]
	} else if len(activeCandidates) == 0 && len(candidates) == 1 {
		// Exactly one late-paid expired order within grace window, and no new order claimed the same amount!
		chosen = candidates[0]
	}

	if chosen != nil {
		paidAt := bill.TransTime
		if paidAt <= 0 {
			paidAt = now
		}
		upd, err := tx.ExecContext(ctx, `
			UPDATE orders
			SET status = ?, lock_active = NULL, alipay_order_no = ?, buyer_account = ?,
			    paid_at = ?, match_source = 'alipay_api', notify_status = ?, next_notify_at = ?
			WHERE id = ? AND status IN (?, ?) AND paid_at = 0`,
			model.OrderStatusPaid, bill.AlipayOrderNo, bill.OtherAccount,
			paidAt, model.NotifyStatusRetrying, now,
			chosen.ID, model.OrderStatusPending, model.OrderStatusExpired,
		)
		if err != nil {
			return true, nil, err
		}
		if n, _ := upd.RowsAffected(); n == 1 {
			_, err = tx.ExecContext(ctx, `
				UPDATE alipay_bills SET match_status = ?, matched_trade_no = ? WHERE id = ?`,
				model.BillMatchMatched, chosen.TradeNo, billID,
			)
			if err != nil {
				return true, nil, err
			}
			chosen.Status = model.OrderStatusPaid
			chosen.LockActive = 0
			chosen.AlipayOrderNo = bill.AlipayOrderNo
			chosen.BuyerAccount = bill.OtherAccount
			chosen.PaidAt = paidAt
			chosen.MatchSource = "alipay_api"
			chosen.NotifyStatus = model.NotifyStatusRetrying
			matchedOrder = chosen
		}
	}

	if err := tx.Commit(); err != nil {
		return false, nil, err
	}
	return true, matchedOrder, nil
}

// ManualCompleteOrder marks an order as paid (optionally binding an unmatched AlipayBill) and schedules callback notification.
func (s *Store) ManualCompleteOrder(ctx context.Context, tradeNo string, billID int64, source string) (*model.Order, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `SELECT `+orderColumns+` FROM orders WHERE trade_no = ?`, strings.TrimSpace(tradeNo))
	o, err := scanOrder(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if o.Status == model.OrderStatusPaid {
		return nil, ErrAlreadyPaid
	}

	now := time.Now().Unix()
	alipayNo := o.AlipayOrderNo
	buyer := o.BuyerAccount
	realCents := o.RealMoneyCents

	if billID > 0 {
		var bStatus, bNo, bBuyer string
		var bCents int64
		err := tx.QueryRowContext(ctx,
			`SELECT match_status, alipay_order_no, other_account, amount_cents FROM alipay_bills WHERE id = ?`, billID,
		).Scan(&bStatus, &bNo, &bBuyer, &bCents)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errors.New("指定的支付宝流水不存在")
		}
		if err != nil {
			return nil, err
		}
		if bStatus == model.BillMatchMatched {
			return nil, errors.New("该笔支付宝流水已关联过其它订单")
		}
		alipayNo = bNo
		buyer = bBuyer
		// Note: if user accidentally paid 100.00 instead of 100.01 and admin binds the 100.00 bill,
		// update real_money_cents to actual paid amount if >= base_money_cents so upstream verification passes!
		if bCents >= o.BaseMoneyCents && bCents < o.BaseMoneyCents+100 {
			realCents = bCents
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE alipay_bills SET match_status = ?, matched_trade_no = ? WHERE id = ?`,
			model.BillMatchMatched, o.TradeNo, billID,
		); err != nil {
			return nil, err
		}
	}

	if source == "" {
		source = "manual_admin"
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE orders
		SET status = ?, lock_active = NULL, real_money_cents = ?, float_cents = ?,
		    alipay_order_no = ?, buyer_account = ?, paid_at = ?, match_source = ?,
		    notify_status = ?, next_notify_at = ?
		WHERE id = ?`,
		model.OrderStatusPaid, realCents, realCents-o.BaseMoneyCents,
		alipayNo, buyer, now, source,
		model.NotifyStatusRetrying, now, o.ID,
	)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetOrderByTradeNo(ctx, o.TradeNo)
}

func (s *Store) MarkOrderRefunded(ctx context.Context, pid, tradeNo, outTradeNo string) (*model.Order, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	var row *sql.Row
	if tradeNo != "" {
		row = s.db.QueryRowContext(ctx, `SELECT `+orderColumns+` FROM orders WHERE pid = ? AND trade_no = ?`, pid, tradeNo)
	} else {
		row = s.db.QueryRowContext(ctx, `SELECT `+orderColumns+` FROM orders WHERE pid = ? AND out_trade_no = ?`, pid, outTradeNo)
	}
	o, err := scanOrder(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE orders SET status = ?, lock_active = NULL WHERE id = ?`, model.OrderStatusRefunded, o.ID)
	if err != nil {
		return nil, err
	}
	o.Status = model.OrderStatusRefunded
	o.LockActive = 0
	return o, nil
}

func (s *Store) UpdateNotifyResult(ctx context.Context, orderID int64, success bool, errMsg string, nextRetryAt int64, exhausted bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if success {
		_, err := s.db.ExecContext(ctx, `
			UPDATE orders
			SET notify_status = ?, notify_count = notify_count + 1, next_notify_at = 0, last_notify_error = ''
			WHERE id = ?`,
			model.NotifyStatusSuccess, orderID,
		)
		return err
	}
	st := model.NotifyStatusRetrying
	if exhausted {
		st = model.NotifyStatusExhausted
	}
	if len(errMsg) > 500 {
		errMsg = errMsg[:500]
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE orders
		SET notify_status = ?, notify_count = notify_count + 1, next_notify_at = ?, last_notify_error = ?
		WHERE id = ?`,
		st, nextRetryAt, errMsg, orderID,
	)
	return err
}

func (s *Store) ListDueNotifyOrders(ctx context.Context, nowUnix int64, limit int) ([]model.Order, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+orderColumns+`
		FROM orders
		WHERE status = ? AND notify_status = ? AND next_notify_at <= ?
		ORDER BY next_notify_at ASC
		LIMIT ?`,
		model.OrderStatusPaid, model.NotifyStatusRetrying, nowUnix, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []model.Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *o)
	}
	return list, rows.Err()
}

type OrderFilter struct {
	Keyword   string
	Status    *int
	AccountID int64
	PID       string
	Limit     int
	Offset    int
}

// ListOrders searches across trade_no, out_trade_no, alipay_order_no, and product_name simultaneously!
// Unlike traditional Epay UI where searching out_trade_no under trade_no returns empty, unified search finds everything.
func (s *Store) ListOrders(ctx context.Context, f OrderFilter) ([]model.Order, int, error) {
	var where []string
	var args []any
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		like := "%" + kw + "%"
		where = append(where, `(trade_no LIKE ? OR out_trade_no LIKE ? OR alipay_order_no LIKE ? OR buyer_account LIKE ? OR product_name LIKE ?)`)
		args = append(args, like, like, like, like, like)
	}
	if f.Status != nil {
		where = append(where, `status = ?`)
		args = append(args, *f.Status)
	}
	if f.AccountID > 0 {
		where = append(where, `account_id = ?`)
		args = append(args, f.AccountID)
	}
	if strings.TrimSpace(f.PID) != "" {
		where = append(where, `pid = ?`)
		args = append(args, strings.TrimSpace(f.PID))
	}
	clause := ""
	if len(where) > 0 {
		clause = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM orders`+clause, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	qArgs := append(append([]any{}, args...), limit, f.Offset)
	rows, err := s.db.QueryContext(ctx, `SELECT `+orderColumns+` FROM orders`+clause+` ORDER BY id DESC LIMIT ? OFFSET ?`, qArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var list []model.Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, 0, err
		}
		list = append(list, *o)
	}
	return list, total, rows.Err()
}

func (s *Store) ListBills(ctx context.Context, matchStatus string, limit int) ([]model.AlipayBill, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	q := `
		SELECT b.id, b.account_id, COALESCE(a.name, ''), b.bill_key, b.alipay_order_no,
		       b.amount_cents, b.direction, b.other_account, b.trans_memo, b.trans_type,
		       b.trans_time, b.trans_time_raw, b.match_status, b.matched_trade_no, b.created_at
		FROM alipay_bills b
		LEFT JOIN alipay_accounts a ON a.id = b.account_id`
	var args []any
	if strings.TrimSpace(matchStatus) != "" {
		q += ` WHERE b.match_status = ?`
		args = append(args, strings.TrimSpace(matchStatus))
	}
	q += ` ORDER BY b.trans_time DESC, b.id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []model.AlipayBill
	for rows.Next() {
		var b model.AlipayBill
		if err := rows.Scan(
			&b.ID, &b.AccountID, &b.AccountName, &b.BillKey, &b.AlipayOrderNo,
			&b.AmountCents, &b.Direction, &b.OtherAccount, &b.TransMemo, &b.TransType,
			&b.TransTime, &b.TransTimeRaw, &b.MatchStatus, &b.MatchedTradeNo, &b.CreatedAt,
		); err != nil {
			return nil, err
		}
		b.Amount = model.FormatCents(b.AmountCents)
		list = append(list, b)
	}
	return list, rows.Err()
}

func (s *Store) IgnoreBill(ctx context.Context, billID int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE alipay_bills SET match_status = ? WHERE id = ? AND match_status = ?`,
		model.BillMatchIgnored, billID, model.BillMatchUnmatched)
	return err
}

type DashboardOverview struct {
	TodayPaidCents     int64 `json:"today_paid_cents"`
	TodayPaidCount     int   `json:"today_paid_count"`
	TodayTotalCount    int   `json:"today_total_count"`
	ActiveLocks        int   `json:"active_locks"`
	UnmatchedBillCount int   `json:"unmatched_bill_count"`
	HealthyAccounts    int   `json:"healthy_accounts"`
	TrippedAccounts    int   `json:"tripped_accounts"`
	NotifyRetrying     int   `json:"notify_retrying"`
}

func (s *Store) GetOverview(ctx context.Context) (*DashboardOverview, error) {
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	var ov DashboardOverview
	_ = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(real_money_cents), 0), COUNT(1) FROM orders WHERE status = ? AND created_at >= ?`,
		model.OrderStatusPaid, dayStart,
	).Scan(&ov.TodayPaidCents, &ov.TodayPaidCount)
	_ = s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM orders WHERE created_at >= ?`, dayStart,
	).Scan(&ov.TodayTotalCount)
	_ = s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM orders WHERE lock_active = 1 AND expire_at > ?`, now.Unix(),
	).Scan(&ov.ActiveLocks)
	_ = s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM alipay_bills WHERE match_status = ?`, model.BillMatchUnmatched,
	).Scan(&ov.UnmatchedBillCount)
	_ = s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM alipay_accounts WHERE enabled = 1 AND health_status = ?`, model.HealthHealthy,
	).Scan(&ov.HealthyAccounts)
	_ = s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM alipay_accounts WHERE enabled = 1 AND health_status = ?`, model.HealthTripped,
	).Scan(&ov.TrippedAccounts)
	_ = s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM orders WHERE status = ? AND notify_status IN (?, ?)`,
		model.OrderStatusPaid, model.NotifyStatusRetrying, model.NotifyStatusExhausted,
	).Scan(&ov.NotifyRetrying)
	return &ov, nil
}
