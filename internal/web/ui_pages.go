package web

import (
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"litepay/internal/model"
)

func (s *Server) renderErrorHTML(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_ = errorTmpl.Execute(w, map[string]any{"Message": msg})
}

func (s *Server) handleCashierPage(w http.ResponseWriter, r *http.Request) {
	tradeNo := strings.Trim(strings.TrimPrefix(r.URL.Path, "/pay/"), "/")
	if tradeNo == "" {
		s.renderErrorHTML(w, http.StatusBadRequest, "缺少订单号")
		return
	}
	now := time.Now().Unix()
	_, _ = s.engine.Store().ReleaseExpiredLocks(r.Context(), now)

	order, err := s.engine.Store().GetOrderByTradeNo(r.Context(), tradeNo)
	if err != nil {
		s.renderErrorHTML(w, http.StatusNotFound, "订单不存在或链接无效")
		return
	}
	rem := order.ExpireAt - now
	if rem < 0 {
		rem = 0
	}
	deepLink := "alipays://platformapi/startapp?saId=10000007&qrcode=" + url.QueryEscape(order.QRCodeURL)
	returnURL := ""
	if order.Status == model.OrderStatusPaid {
		returnURL = s.engine.BuildSignedReturnURL(r.Context(), order)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = cashierTmpl.Execute(w, map[string]any{
		"Order":            order,
		"RemainingSeconds": rem,
		"AlipayDeepLink":   template.URL(deepLink),
		"ReturnURL":        returnURL,
		"HasFloat":         order.FloatCents > 0,
	})
}

func (s *Server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(adminHTML))
}

var errorTmpl = template.Must(template.New("err").Parse(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="UTF-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>支付提示 - LitePay</title>
<style>
body{margin:0;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;background:#f4f6f9;display:flex;align-items:center;justify-content:center;min-height:100vh}
.card{background:#fff;border-radius:16px;padding:32px 28px;max-width:420px;width:90%;box-shadow:0 10px 30px rgba(0,0,0,.06);text-align:center}
.icon{width:56px;height:56px;border-radius:50%;background:#fee2e2;color:#dc2626;display:inline-flex;align-items:center;justify-content:center;font-size:28px;font-weight:700;margin-bottom:16px}
h2{margin:0 0 10px;font-size:20px;color:#111827}
p{margin:0;color:#4b5563;line-height:1.6;font-size:14px;word-break:break-word}
</style>
</head>
<body>
<div class="card">
  <div class="icon">!</div>
  <h2>无法拉起收银台</h2>
  <p>{{.Message}}</p>
</div>
</body>
</html>`))

var cashierTmpl = template.Must(template.New("cashier").Funcs(template.FuncMap{
	"isPaid":    func(st int) bool { return st == model.OrderStatusPaid },
	"isExpired": func(st int, rem int64) bool { return st != model.OrderStatusPaid && (st != model.OrderStatusPending || rem <= 0) },
}).Parse(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width,initial-scale=1,maximum-scale=1">
<title>支付宝安全收银台 - ¥{{.Order.RealMoney}}</title>
<style>
*{box-sizing:border-box}
body{margin:0;font-family:-apple-system,BlinkMacSystemFont,"PingFang SC","Microsoft YaHei",sans-serif;background:linear-gradient(180deg,#1677ff 0%,#1677ff 210px,#f3f6fb 210px);min-height:100vh;padding:24px 14px;color:#111827}
.wrap{max-width:430px;margin:0 auto}
.brand{display:flex;align-items:center;justify-content:center;gap:10px;color:#fff;margin-bottom:18px}
.brand-badge{width:34px;height:34px;border-radius:10px;background:#fff;color:#1677ff;font-weight:800;font-size:20px;display:flex;align-items:center;justify-content:center}
.brand-title{font-size:20px;font-weight:700;letter-spacing:.3px}
.card{background:#fff;border-radius:20px;box-shadow:0 16px 40px rgba(15,23,42,.1);padding:24px 22px;text-align:center;position:relative;overflow:hidden}
.label{font-size:13px;color:#6b7280;margin-bottom:4px}
.amount-row{display:flex;align-items:baseline;justify-content:center;gap:4px;margin:4px 0 10px}
.currency{font-size:24px;font-weight:700;color:#111827}
.amount{font-size:44px;font-weight:800;color:#111827;letter-spacing:-0.5px;font-variant-numeric:tabular-nums}
.copy-btn{display:inline-flex;align-items:center;gap:6px;background:#eff6ff;color:#1677ff;border:1px solid #bfdbfe;border-radius:999px;padding:6px 14px;font-size:13px;font-weight:600;cursor:pointer;transition:.15s}
.copy-btn:hover{background:#dbeafe}
.warn-box{margin:14px 0 0;background:#fff7ed;border:1.5px solid #fdba74;border-radius:12px;padding:10px 12px;text-align:left;font-size:13px;color:#9a3412;line-height:1.55}
.warn-box strong{color:#c2410c;font-size:14px}
.normal-tip{margin:12px 0 0;background:#f0fdf4;border:1px solid #bbf7d0;border-radius:10px;padding:8px 12px;font-size:13px;color:#166534}
.qr-box{position:relative;width:236px;height:236px;margin:18px auto 12px;padding:10px;border:2px solid #e5e7eb;border-radius:16px;background:#fff;display:flex;align-items:center;justify-content:center}
.qr-box img{width:212px;height:212px;display:block}
.overlay{position:absolute;inset:0;background:rgba(15,23,42,.86);border-radius:14px;display:none;flex-direction:column;align-items:center;justify-content:center;color:#fff;padding:16px}
.overlay.show{display:flex}
.overlay-icon{font-size:38px;margin-bottom:8px}
.overlay-title{font-size:17px;font-weight:700;margin-bottom:4px}
.overlay-sub{font-size:12px;color:#cbd5e1}
.timer{font-size:14px;color:#374151;margin:8px 0 14px;font-variant-numeric:tabular-nums}
.timer b{color:#dc2626;font-size:16px}
.app-btn{display:block;width:100%;background:#1677ff;color:#fff;text-decoration:none;font-weight:700;font-size:15px;padding:13px 16px;border-radius:12px;margin-top:8px;box-shadow:0 6px 16px rgba(22,119,255,.25)}
.app-btn:active{transform:translateY(1px)}
.steps{margin-top:16px;padding-top:14px;border-top:1px dashed #e5e7eb;text-align:left;font-size:12.5px;color:#6b7280;line-height:1.7}
.meta{margin-top:12px;padding-top:12px;border-top:1px solid #f1f5f9;display:flex;justify-content:space-between;font-size:12px;color:#9ca3af}
.toast{position:fixed;bottom:24px;left:50%;transform:translateX(-50%);background:#111827;color:#fff;padding:8px 16px;border-radius:999px;font-size:13px;opacity:0;pointer-events:none;transition:.2s}
.toast.show{opacity:1}
</style>
</head>
<body>
<div class="wrap">
  <div class="brand">
    <div class="brand-badge">支</div>
    <div class="brand-title">支付宝扫码付款</div>
  </div>

  <div class="card">
    <div class="label">本次应付金额（元）</div>
    <div class="amount-row">
      <span class="currency">¥</span>
      <span class="amount" id="realMoney">{{.Order.RealMoney}}</span>
    </div>
    <button type="button" class="copy-btn" onclick="copyAmount()">复制精确金额 {{.Order.RealMoney}}</button>

    {{if .HasFloat}}
    <div class="warn-box">
      <strong>重要提示：请务必输入 ¥{{.Order.RealMoney}}</strong><br>
      当前同金额并发较多，系统已自动增加 <b>0.{{printf "%02d" .Order.FloatCents}} 元</b> 唯一识别尾数。扫码后请严格输入 <strong>{{.Order.RealMoney}}</strong>（尾差会自动折算入账），切勿输成 {{.Order.BaseMoney}}！
    </div>
    {{else}}
    <div class="normal-tip">打开支付宝「扫一扫」，输入上方金额 <b>¥{{.Order.RealMoney}}</b> 完成支付即可秒级自动到账</div>
    {{end}}

    <div class="qr-box">
      {{if not (isPaid .Order.Status)}}
      <img id="qrImg" src="/api/cashier/qr.png?trade_no={{.Order.TradeNo}}" alt="支付宝收款码">
      {{end}}
      <div id="paidOverlay" class="overlay {{if isPaid .Order.Status}}show{{end}}" style="background:rgba(5,150,105,.93)">
        <div class="overlay-icon">✓</div>
        <div class="overlay-title">支付成功</div>
        <div class="overlay-sub">已确认到账，正在返回商户页面...</div>
      </div>
      <div id="expOverlay" class="overlay {{if isExpired .Order.Status .RemainingSeconds}}show{{end}}">
        <div class="overlay-icon">✕</div>
        <div class="overlay-title">订单已过期</div>
        <div class="overlay-sub">请勿继续扫码付款，返回商户重新发起即可</div>
      </div>
    </div>

    <div class="timer" id="timerBox">
      请在 <b id="countdown">--:--</b> 内完成支付，付完无需关闭页面自动跳转
    </div>

    <a id="openAppBtn" class="app-btn" href="{{.AlipayDeepLink}}">手机端一键唤醒支付宝 App 付款</a>

    <div class="steps">
      1. 电脑端请直接使用手机支付宝「扫一扫」上方二维码；<br>
      2. 手机端可点击蓝色按钮唤醒支付宝（或截图后在支付宝扫一扫选择相册图片）；<br>
      3. 输入金额 <b>¥{{.Order.RealMoney}}</b> 付款后，约 2~5 秒自动到账跳转。
    </div>

    <div class="meta">
      <span>商户单号：{{.Order.OutTradeNo}}</span>
      <span>商品：{{.Order.ProductName}}</span>
    </div>
  </div>
</div>
<div id="toast" class="toast">已复制金额 {{.Order.RealMoney}}</div>

<script>
(function(){
  var tradeNo = "{{.Order.TradeNo}}";
  var realMoney = "{{.Order.RealMoney}}";
  var remaining = {{.RemainingSeconds}};
  var status = {{.Order.Status}};
  var initialReturnUrl = "{{.ReturnURL}}";

  window.copyAmount = function(){
    if(navigator.clipboard && navigator.clipboard.writeText){
      navigator.clipboard.writeText(realMoney);
    }
    var t = document.getElementById("toast");
    t.classList.add("show");
    setTimeout(function(){ t.classList.remove("show"); }, 1800);
  };

  function fmt(sec){
    if(sec < 0) sec = 0;
    var m = Math.floor(sec / 60);
    var s = sec % 60;
    return (m < 10 ? "0"+m : m) + ":" + (s < 10 ? "0"+s : s);
  }

  function renderState(){
    document.getElementById("countdown").textContent = fmt(remaining);
    if(status === 1){
      document.getElementById("paidOverlay").classList.add("show");
      document.getElementById("expOverlay").classList.remove("show");
      document.getElementById("openAppBtn").style.display = "none";
      document.getElementById("timerBox").innerHTML = "<b style='color:#059669'>✓ 已成功到账！</b>";
      return;
    }
    if(status !== 0 || remaining <= 0){
      document.getElementById("expOverlay").classList.add("show");
      document.getElementById("openAppBtn").style.display = "none";
      document.getElementById("timerBox").innerHTML = "该收款码已超时释放，请返回商户页重新发起";
    }
  }

  renderState();
  if(status === 1 && initialReturnUrl){
    setTimeout(function(){ window.location.href = initialReturnUrl; }, 1200);
  }

  var tick = setInterval(function(){
    if(status !== 0) { clearInterval(tick); return; }
    remaining--;
    renderState();
    if(remaining <= 0) clearInterval(tick);
  }, 1000);

  var poll = setInterval(function(){
    if(status === 1) { clearInterval(poll); return; }
    fetch("/api/cashier/status?trade_no=" + encodeURIComponent(tradeNo), {cache: "no-store"})
      .then(function(r){ return r.json(); })
      .then(function(d){
        if(!d || !d.ok) return;
        status = d.status;
        remaining = d.remaining_seconds;
        renderState();
        if(d.status === 1){
          clearInterval(poll);
          if(d.return_url){
            setTimeout(function(){ window.location.href = d.return_url; }, 1000);
          }
        } else if(d.status !== 0 && d.remaining_seconds <= 0){
          clearInterval(poll);
        }
      }).catch(function(){});
  }, 2000);
})();
</script>
</body>
</html>`))

const adminHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>LitePay 控制台 — 个人支付宝官方账单免签网关</title>
<style>
:root{--primary:#1677ff;--bg:#f4f6f9;--card:#fff;--border:#e5e7eb;--text:#111827;--muted:#6b7280;--ok:#059669;--warn:#d97706;--err:#dc2626}
*{box-sizing:border-box}
body{margin:0;font-family:-apple-system,BlinkMacSystemFont,"PingFang SC","Microsoft YaHei",sans-serif;background:var(--bg);color:var(--text);font-size:14px}
header{background:#fff;border-bottom:1px solid var(--border);padding:0 24px;height:58px;display:flex;align-items:center;justify-content:space-between;position:sticky;top:0;z-index:20}
.logo{display:flex;align-items:center;gap:10px;font-weight:800;font-size:18px;color:#0f172a}
.logo-icon{width:30px;height:30px;border-radius:8px;background:var(--primary);color:#fff;display:flex;align-items:center;justify-content:center;font-size:16px}
.tabs{display:flex;gap:6px}
.tab{padding:8px 15px;border-radius:8px;cursor:pointer;font-weight:600;color:var(--muted);border:none;background:transparent;font-size:14px}
.tab.active{background:#eff6ff;color:var(--primary)}
.badge-cnt{background:var(--err);color:#fff;border-radius:999px;padding:1px 7px;font-size:11px;margin-left:4px}
.container{max-width:1280px;margin:20px auto;padding:0 20px}
.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(200px,1fr));gap:14px;margin-bottom:20px}
.stat{background:var(--card);border:1px solid var(--border);border-radius:14px;padding:16px 18px}
.stat-label{color:var(--muted);font-size:12.5px;margin-bottom:6px}
.stat-val{font-size:24px;font-weight:800;font-variant-numeric:tabular-nums}
.panel{background:var(--card);border:1px solid var(--border);border-radius:14px;padding:18px 20px;margin-bottom:20px}
.panel-head{display:flex;align-items:center;justify-content:space-between;flex-wrap:wrap;gap:10px;margin-bottom:14px}
.panel-title{font-size:16px;font-weight:700;margin:0}
.btn{padding:7px 14px;border-radius:8px;border:1px solid var(--border);background:#fff;cursor:pointer;font-weight:600;font-size:13px;color:var(--text)}
.btn:hover{background:#f9fafb}
.btn-primary{background:var(--primary);border-color:var(--primary);color:#fff}
.btn-primary:hover{background:#0958d9}
.btn-sm{padding:4px 10px;font-size:12px;border-radius:6px}
.btn-danger{color:var(--err);border-color:#fecaca}
table{width:100%;border-collapse:collapse;font-size:13px}
th,td{padding:10px 8px;border-bottom:1px solid #f1f5f9;text-align:left;vertical-align:middle}
th{color:var(--muted);font-weight:600;background:#f8fafc}
.tag{display:inline-block;padding:2px 8px;border-radius:999px;font-size:11.5px;font-weight:600}
.tag-ok{background:#d1fae5;color:#065f46}
.tag-warn{background:#fef3c7;color:#92400e}
.tag-err{background:#fee2e2;color:#991b1b}
.tag-gray{background:#f1f5f9;color:#475569}
input,select,textarea{padding:8px 10px;border:1px solid #d1d5db;border-radius:8px;font-size:13px;font-family:inherit;width:100%}
textarea{resize:vertical;min-height:64px;font-family:ui-monospace,Consolas,monospace;font-size:12px}
.form-grid{display:grid;grid-template-columns:1fr 1fr;gap:12px}
.field label{display:block;font-size:12.5px;font-weight:600;margin-bottom:4px;color:#374151}
.field small{color:var(--muted);font-size:11.5px}
.modal-bg{position:fixed;inset:0;background:rgba(15,23,42,.5);display:none;align-items:center;justify-content:center;z-index:50;padding:16px}
.modal-bg.show{display:flex}
.modal{background:#fff;border-radius:16px;max-width:680px;width:100%;max-height:90vh;overflow-y:auto;padding:22px 24px}
.modal h3{margin:0 0 14px;font-size:17px}
.section-sep{margin:14px 0 8px;padding-top:12px;border-top:1px solid var(--border);font-weight:700;font-size:13px;color:var(--primary)}
.mono{font-family:ui-monospace,Consolas,monospace;font-size:12px}
.hidden{display:none}
</style>
</head>
<body>
<header>
  <div class="logo"><div class="logo-icon">L</div>LitePay 免签网关</div>
  <div class="tabs">
    <button class="tab active" onclick="switchTab('pool', this)">支付宝轮询池</button>
    <button class="tab" onclick="switchTab('orders', this)">订单明细</button>
    <button class="tab" onclick="switchTab('bills', this)">支付宝流水池 <span id="unmatchedBadge" class="badge-cnt hidden">0</span></button>
    <button class="tab" onclick="switchTab('merchants', this)">商户接入 (new-api / sub2api)</button>
  </div>
  <div>
    <button class="btn btn-sm" onclick="createTestOrder()">⚡ 发起测试单</button>
    <button class="btn btn-sm" onclick="logoutToken()">退出密钥</button>
  </div>
</header>

<div id="authGate" class="container hidden">
  <div class="panel" style="max-width:420px;margin:60px auto;text-align:center">
    <h3 style="margin-top:0">输入 LitePay Admin Token</h3>
    <p style="color:var(--muted);font-size:13px">首次启动时已在服务端控制台日志打印初始 Admin Token（或由环境变量 LITEPAY_ADMIN_TOKEN 指定）</p>
    <input type="password" id="tokenInput" placeholder="粘贴 Admin Token" style="margin-bottom:12px">
    <button class="btn btn-primary" style="width:100%" onclick="saveToken()">进入控制台</button>
  </div>
</div>

<div id="mainApp" class="container hidden">
  <div class="grid">
    <div class="stat"><div class="stat-label">今日成功收款</div><div class="stat-val" id="stTodayMoney">¥0.00</div><div style="font-size:12px;color:var(--muted)" id="stTodayCnt">0 / 0 笔</div></div>
    <div class="stat"><div class="stat-label">健康在线通道 / 熔断</div><div class="stat-val"><span id="stHealthy" style="color:var(--ok)">0</span> / <span id="stTripped" style="color:var(--err)">0</span></div><div style="font-size:12px;color:var(--muted)">RSA2 私钥直连官方账单</div></div>
    <div class="stat"><div class="stat-label">当前锁码等待中</div><div class="stat-val" id="stLocks">0</div><div style="font-size:12px;color:var(--muted)" id="stConfigSummary">--</div></div>
    <div class="stat"><div class="stat-label">未匹配悬空到账流水</div><div class="stat-val" id="stUnmatched">0</div><div style="font-size:12px;color:var(--muted)">超时/输错金额一键补单</div></div>
  </div>

  <!-- TAB 1: POOL -->
  <div id="tab-pool" class="panel">
    <div class="panel-head">
      <div>
        <h3 class="panel-title">支付宝收款号轮询池</h3>
        <div style="font-size:12.5px;color:var(--muted);margin-top:3px">原理：静态收钱码（零转账风控）+ 开放平台「账务流水查询」RSA2 轮询（永不掉线、异常自动熔断摘除）</div>
      </div>
      <div style="display:flex;gap:8px">
        <button class="btn" onclick="loadAll()">刷新状态</button>
        <button class="btn btn-primary" onclick="openAccountModal(null)">+ 新增支付宝通道</button>
      </div>
    </div>
    <div style="overflow-x:auto">
      <table>
        <thead>
          <tr>
            <th>ID / 通道名称</th>
            <th>健康探针状态</th>
            <th>权重 / 轮询次数</th>
            <th>当前锁码</th>
            <th>今日已收</th>
            <th>收款风控规则</th>
            <th>启用</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody id="accountsTbody"></tbody>
      </table>
    </div>
  </div>

  <!-- TAB 2: ORDERS -->
  <div id="tab-orders" class="panel hidden">
    <div class="panel-head">
      <h3 class="panel-title">全量订单明细（永不自动删单）</h3>
      <div style="display:flex;gap:8px;flex-wrap:wrap">
        <input id="orderKw" placeholder="一键通搜：商户单号(USR...) / 平台单号 / 支付宝单号" style="width:310px" onkeydown="if(event.key==='Enter')loadOrders()">
        <select id="orderStatus" style="width:120px" onchange="loadOrders()">
          <option value="">全部状态</option>
          <option value="1">已支付</option>
          <option value="0">待支付</option>
          <option value="2">已过期</option>
        </select>
        <button class="btn btn-primary" onclick="loadOrders()">搜索</button>
      </div>
    </div>
    <div style="overflow-x:auto">
      <table>
        <thead>
          <tr>
            <th>时间</th>
            <th>商户单号 / 平台单号</th>
            <th>分配通道</th>
            <th>实付金额 (原价)</th>
            <th>支付状态 / 支付宝流水</th>
            <th>下游回调</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody id="ordersTbody"></tbody>
      </table>
    </div>
  </div>

  <!-- TAB 3: BILLS -->
  <div id="tab-bills" class="panel hidden">
    <div class="panel-head">
      <div>
        <h3 class="panel-title">支付宝官方账务流水池</h3>
        <div style="font-size:12.5px;color:var(--muted);margin-top:3px">所有进入支付宝余额的收款流水均自动归档；如遇买家超时才付或手滑输错尾数，在此直接点「关联补单」即可触发回调入账</div>
      </div>
      <div style="display:flex;gap:8px">
        <select id="billFilter" style="width:150px" onchange="loadBills()">
          <option value="unmatched">仅看未匹配悬空流水</option>
          <option value="">全部到账流水</option>
        </select>
        <button class="btn" onclick="loadBills()">刷新</button>
      </div>
    </div>
    <div style="overflow-x:auto">
      <table>
        <thead>
          <tr>
            <th>支付宝入账时间</th>
            <th>收款通道</th>
            <th>到账金额</th>
            <th>付款方 / 摘要</th>
            <th>支付宝单号</th>
            <th>匹配状态</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody id="billsTbody"></tbody>
      </table>
    </div>
  </div>

  <!-- TAB 4: MERCHANTS -->
  <div id="tab-merchants" class="panel hidden">
    <div class="panel-head">
      <div>
        <h3 class="panel-title">接入商户凭证 & 对接指南</h3>
        <div style="font-size:12.5px;color:var(--muted);margin-top:3px">100% 兼容易支付标准协议（/submit.php、/mapi.php、/api.php?act=order），new-api 与 sub2api 零改代码直连</div>
      </div>
      <button class="btn btn-primary" onclick="addMerchantPrompt()">+ 新增商户 PID</button>
    </div>
    <div id="guideBox" style="background:#eff6ff;border:1px solid #bfdbfe;border-radius:10px;padding:12px 14px;margin-bottom:14px;font-size:13px;line-height:1.7"></div>
    <table>
      <thead>
        <tr><th>PID</th><th>商户名称</th><th>商户密钥 (Key)</th><th>状态</th><th>操作</th></tr>
      </thead>
      <tbody id="merchantsTbody"></tbody>
    </table>
  </div>
</div>

<!-- Account Edit Modal -->
<div id="accModal" class="modal-bg">
  <div class="modal">
    <h3 id="accModalTitle">配置支付宝收款通道</h3>
    <input type="hidden" id="f_id">
    <div class="form-grid">
      <div class="field"><label>* 通道名称</label><input id="f_name" placeholder="例如：支付宝-LQQ (**琴)"></div>
      <div class="field"><label>权重 (轮询比例)</label><input type="number" id="f_weight" value="50"></div>
    </div>
    <div class="field" style="margin-top:10px">
      <label>* 个人/商家静态收款码链接 (qr.alipay.com)</label>
      <div style="display:flex;gap:8px">
        <input id="f_qrcode" placeholder="https://qr.alipay.com/fkx11149wqdai7ph2gvau6f">
        <label class="btn" style="white-space:nowrap;margin:0">
          📷 解析二维码图片
          <input type="file" accept="image/*" style="display:none" onchange="decodeQRFile(this)">
        </label>
      </div>
      <small>可直接上传支付宝保存的收钱码截图自动识别（需现代浏览器支持 BarcodeDetector），或用草料/微信扫出 https://qr.alipay.com/... 粘贴</small>
    </div>

    <div class="section-sep">开放平台「账务流水查询」凭证（RSA2 直连，永久不掉线）</div>
    <div class="form-grid">
      <div class="field"><label>* 应用 APPID</label><input id="f_appid" placeholder="例如：2021004123456789"></div>
      <div class="field"><label>支付宝 UID (选填备注)</label><input id="f_uid" placeholder="2088开头的16位数字"></div>
    </div>
    <div class="field" style="margin-top:10px">
      <label>应用私钥 (RSA2 Private Key，编辑时留空则保留原密钥)</label>
      <textarea id="f_priv" placeholder="粘贴支付宝密钥生成工具生成的单行 Base64 私钥或 PEM 私钥"></textarea>
    </div>
    <div class="field" style="margin-top:10px">
      <label>支付宝公钥 (Alipay Public Key，强烈建议填写以校验网关响应签名；留空保留原值)</label>
      <textarea id="f_pub" placeholder="粘贴开放平台后台的「支付宝公钥」（注意不是应用公钥）"></textarea>
    </div>

    <div class="section-sep">收款风控与限额规则（0 表示不限制）</div>
    <div class="form-grid">
      <div class="field"><label>单笔最低金额 (元)</label><input type="number" step="0.01" id="f_min" value="0"></div>
      <div class="field"><label>单笔最高金额 (元)</label><input type="number" step="0.01" id="f_max" value="0"></div>
      <div class="field"><label>短时频率：几分钟内</label><input type="number" id="f_wmin" value="0"></div>
      <div class="field"><label>短时频率：最多收款笔数</label><input type="number" id="f_wcnt" value="0"></div>
      <div class="field"><label>短时频率：最多收款金额 (元)</label><input type="number" step="0.01" id="f_wamt" value="0"></div>
      <div class="field"><label>短时统计口径</label>
        <select id="f_wmode"><option value="paid">仅统计已支付</option><option value="all">全部创建订单</option></select>
      </div>
      <div class="field"><label>每日最高收款金额 (元)</label><input type="number" step="0.01" id="f_damt" value="0"></div>
      <div class="field"><label>每日最多收款笔数</label><input type="number" id="f_dcnt" value="0"></div>
      <div class="field"><label>每日可用起始时间 (如 08:00)</label><input id="f_start" placeholder="留空全天可用"></div>
      <div class="field"><label>每日可用结束时间 (如 23:30)</label><input id="f_end" placeholder="留空全天可用"></div>
    </div>
    <div style="margin-top:16px;display:flex;justify-content:space-between;align-items:center">
      <label style="display:flex;align-items:center;gap:6px;cursor:pointer">
        <input type="checkbox" id="f_enabled" checked style="width:auto"> 保存后启用该通道
      </label>
      <div style="display:flex;gap:8px">
        <button class="btn" onclick="closeAccModal()">取消</button>
        <button class="btn btn-primary" onclick="submitAccount()">保存并自动验活</button>
      </div>
    </div>
  </div>
</div>

<script>
var accountsCache = [];
function getToken(){ return localStorage.getItem("litepay_token") || ""; }
function saveToken(){
  var v = document.getElementById("tokenInput").value.trim();
  if(!v) return;
  localStorage.setItem("litepay_token", v);
  initApp();
}
function logoutToken(){
  localStorage.removeItem("litepay_token");
  location.reload();
}
async function api(path, opts){
  opts = opts || {};
  opts.headers = Object.assign({"Authorization": "Bearer " + getToken(), "Content-Type": "application/json"}, opts.headers || {});
  var r = await fetch(path, opts);
  if(r.status === 401){
    document.getElementById("authGate").classList.remove("hidden");
    document.getElementById("mainApp").classList.add("hidden");
    throw new Error("unauthorized");
  }
  return r.json();
}
function fmtTime(ts){
  if(!ts) return "-";
  var d = new Date(ts * 1000);
  return d.toLocaleString("zh-CN", {hour12:false});
}
function fmtYuan(cents){ return (Number(cents||0)/100).toFixed(2); }
function esc(s){
  return String(s == null ? "" : s).replace(/[&<>"']/g, function(c){
    return {"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c];
  });
}

function switchTab(name, btn){
  document.querySelectorAll(".tab").forEach(function(b){ b.classList.remove("active"); });
  btn.classList.add("active");
  ["pool","orders","bills","merchants"].forEach(function(t){
    document.getElementById("tab-"+t).classList.toggle("hidden", t !== name);
  });
  if(name === "orders") loadOrders();
  if(name === "bills") loadBills();
  if(name === "merchants") loadMerchants();
}

async function initApp(){
  if(!getToken()){
    document.getElementById("authGate").classList.remove("hidden");
    return;
  }
  try {
    await loadAll();
    document.getElementById("authGate").classList.add("hidden");
    document.getElementById("mainApp").classList.remove("hidden");
  } catch(e){}
}

async function loadAll(){
  var d = await api("/api/admin/overview");
  if(d.ok){
    var o = d.overview;
    document.getElementById("stTodayMoney").textContent = "¥" + fmtYuan(o.today_paid_cents);
    document.getElementById("stTodayCnt").textContent = "已付 " + o.today_paid_count + " / 总计 " + o.today_total_count + " 笔";
    document.getElementById("stHealthy").textContent = o.healthy_accounts;
    document.getElementById("stTripped").textContent = o.tripped_accounts;
    document.getElementById("stLocks").textContent = o.active_locks;
    document.getElementById("stUnmatched").textContent = o.unmatched_bill_count;
    document.getElementById("stConfigSummary").textContent =
      "锁码 " + d.config.order_ttl_sec + "s | 最大递增 +0." + String(d.config.max_float_steps).padStart(2,"0") + " 元";
    var badge = document.getElementById("unmatchedBadge");
    badge.textContent = o.unmatched_bill_count;
    badge.classList.toggle("hidden", o.unmatched_bill_count === 0);
    document.getElementById("guideBox").innerHTML =
      "<b>new-api 配置方法</b>：系统设置 → 支付设置 → 易支付设置 → 支付地址填 <code class='mono'>" + esc(d.public_url) + "</code>，查单接口选 <b><code>GET /api.php?act=order</code></b>（支持微幅递增金额自动按实付折算入账），支付方式勾选 <code>支付宝</code>。<br>" +
      "<b>sub2api 配置方法</b>：后台 → 支付设置 → EasyPay → 接口地址填 <code class='mono'>" + esc(d.public_url) + "</code>，填入下方对应的 PID 与密钥即可（两个站共用同一套防撞单金额锁，绝不串单）。";
  }
  await loadAccounts();
}

async function loadAccounts(){
  var d = await api("/api/admin/accounts");
  accountsCache = d.accounts || [];
  var tb = document.getElementById("accountsTbody");
  if(!accountsCache.length){
    tb.innerHTML = "<tr><td colspan='8' style='text-align:center;color:var(--muted);padding:28px'>暂未添加支付宝通道，点击右上角「+ 新增支付宝通道」添加你的个人收钱码与开放平台 APPID</td></tr>";
    return;
  }
  tb.innerHTML = accountsCache.map(function(a){
    var hTag = "<span class='tag tag-gray'>待探针检测</span>";
    if(a.health_status === "healthy") hTag = "<span class='tag tag-ok'>✓ 健康在线</span>";
    else if(a.health_status === "degraded") hTag = "<span class='tag tag-warn'>! 异常重试 ("+a.consecutive_failures+")</span>";
    else if(a.health_status === "tripped") hTag = "<span class='tag tag-err'>✕ 已熔断摘除</span>";
    var errHtml = a.last_error ? "<div style='color:var(--err);font-size:11.5px;max-width:240px;word-break:break-all;margin-top:3px'>" + esc(a.last_error) + "</div>" : "";
    var checkTime = a.last_check_at ? "<div style='color:var(--muted);font-size:11px;margin-top:2px'>最近心跳: "+fmtTime(a.last_check_at)+"</div>" : "";
    var rules = [];
    if(a.min_amount_cents || a.max_amount_cents) rules.push("单笔 " + fmtYuan(a.min_amount_cents) + "~" + (a.max_amount_cents?fmtYuan(a.max_amount_cents):"∞"));
    if(a.daily_max_amount_cents) rules.push("日限 ¥" + fmtYuan(a.daily_max_amount_cents));
    if(a.daily_max_count) rules.push("日限 " + a.daily_max_count + "笔");
    if(a.window_minutes) rules.push(a.window_minutes + "m内≤" + (a.window_max_count||"∞") + "笔");
    return "<tr>" +
      "<td><b>#" + a.id + " " + esc(a.name) + "</b><div class='mono' style='color:var(--muted)'>APPID: " + esc(a.app_id||"未填") + "</div></td>" +
      "<td>" + hTag + checkTime + errHtml + "</td>" +
      "<td>权重 <b>" + a.weight + "</b><div style='color:var(--muted);font-size:12px'>已轮询 " + a.poll_count + " 次</div></td>" +
      "<td><b>" + a.active_lock_count + "</b> 笔</td>" +
      "<td><b>¥" + fmtYuan(a.today_paid_cents) + "</b> (" + a.today_paid_count + "笔)</td>" +
      "<td style='font-size:12px;color:#4b5563'>" + (rules.length ? esc(rules.join(" | ")) : "无限制") + "</td>" +
      "<td><input type='checkbox' style='width:auto' " + (a.enabled?"checked":"") + " onchange='toggleAcc("+a.id+", this.checked)'></td>" +
      "<td style='white-space:nowrap'>" +
        "<button class='btn btn-sm' onclick='probeAcc("+a.id+")'>验活</button> " +
        "<button class='btn btn-sm' onclick='editAcc("+a.id+")'>编辑</button> " +
        "<button class='btn btn-sm btn-danger' onclick='delAcc("+a.id+")'>删除</button>" +
      "</td></tr>";
  }).join("");
}

function openAccountModal(a){
  document.getElementById("f_id").value = a ? a.id : "";
  document.getElementById("f_name").value = a ? a.name : "";
  document.getElementById("f_weight").value = a ? a.weight : 50;
  document.getElementById("f_qrcode").value = a ? a.qrcode_url : "";
  document.getElementById("f_appid").value = a ? a.app_id : "";
  document.getElementById("f_uid").value = a ? a.alipay_uid : "";
  document.getElementById("f_priv").value = "";
  document.getElementById("f_pub").value = "";
  document.getElementById("f_min").value = a && a.min_amount_cents ? (a.min_amount_cents/100) : 0;
  document.getElementById("f_max").value = a && a.max_amount_cents ? (a.max_amount_cents/100) : 0;
  document.getElementById("f_wmin").value = a ? a.window_minutes : 0;
  document.getElementById("f_wcnt").value = a ? a.window_max_count : 0;
  document.getElementById("f_wamt").value = a && a.window_max_amount_cents ? (a.window_max_amount_cents/100) : 0;
  document.getElementById("f_wmode").value = a ? (a.window_stat_mode||"paid") : "paid";
  document.getElementById("f_damt").value = a && a.daily_max_amount_cents ? (a.daily_max_amount_cents/100) : 0;
  document.getElementById("f_dcnt").value = a ? a.daily_max_count : 0;
  document.getElementById("f_start").value = a ? a.active_start_hhmm : "";
  document.getElementById("f_end").value = a ? a.active_end_hhmm : "";
  document.getElementById("f_enabled").checked = a ? a.enabled : true;
  document.getElementById("accModal").classList.add("show");
}
function closeAccModal(){ document.getElementById("accModal").classList.remove("show"); }
function editAcc(id){
  var a = accountsCache.find(function(x){ return x.id === id; });
  if(a) openAccountModal(a);
}
async function decodeQRFile(input){
  if(!input.files || !input.files[0]) return;
  if(!("BarcodeDetector" in window)){
    alert("当前浏览器不支持本地 BarcodeDetector，请使用新版 Chrome/Edge 或直接粘贴 https://qr.alipay.com/... 链接");
    return;
  }
  try {
    var bmp = await createImageBitmap(input.files[0]);
    var det = new BarcodeDetector({formats: ["qr_code"]});
    var codes = await det.detect(bmp);
    if(codes && codes.length > 0){
      document.getElementById("f_qrcode").value = codes[0].rawValue;
    } else {
      alert("未能从图片中识别出二维码，请裁剪只保留二维码部分再试");
    }
  } catch(e){ alert("识别失败: " + e.message); }
}
async function submitAccount(){
  var body = {
    id: Number(document.getElementById("f_id").value || 0),
    name: document.getElementById("f_name").value,
    weight: Number(document.getElementById("f_weight").value || 50),
    qrcode_url: document.getElementById("f_qrcode").value,
    app_id: document.getElementById("f_appid").value,
    alipay_uid: document.getElementById("f_uid").value,
    app_private_key: document.getElementById("f_priv").value,
    alipay_public_key: document.getElementById("f_pub").value,
    min_amount_cents: Math.round(Number(document.getElementById("f_min").value || 0) * 100),
    max_amount_cents: Math.round(Number(document.getElementById("f_max").value || 0) * 100),
    window_minutes: Number(document.getElementById("f_wmin").value || 0),
    window_max_count: Number(document.getElementById("f_wcnt").value || 0),
    window_max_amount_cents: Math.round(Number(document.getElementById("f_wamt").value || 0) * 100),
    window_stat_mode: document.getElementById("f_wmode").value,
    daily_max_amount_cents: Math.round(Number(document.getElementById("f_damt").value || 0) * 100),
    daily_max_count: Number(document.getElementById("f_dcnt").value || 0),
    active_start_hhmm: document.getElementById("f_start").value,
    active_end_hhmm: document.getElementById("f_end").value,
    enabled: document.getElementById("f_enabled").checked
  };
  var d = await api("/api/admin/accounts", {method:"POST", body:JSON.stringify(body)});
  if(!d.ok){ alert(d.msg || "保存失败"); return; }
  closeAccModal();
  setTimeout(loadAll, 600);
}
async function toggleAcc(id, en){
  await api("/api/admin/accounts/toggle", {method:"POST", body:JSON.stringify({id:id, enabled:en})});
  loadAll();
}
async function probeAcc(id){
  var d = await api("/api/admin/accounts/probe", {method:"POST", body:JSON.stringify({id:id})});
  alert(d.msg);
  loadAll();
}
async function delAcc(id){
  if(!confirm("确认删除该通道？")) return;
  var d = await api("/api/admin/accounts/delete", {method:"POST", body:JSON.stringify({id:id})});
  if(!d.ok) alert(d.msg);
  loadAll();
}

async function loadOrders(){
  var kw = encodeURIComponent(document.getElementById("orderKw").value.trim());
  var st = encodeURIComponent(document.getElementById("orderStatus").value);
  var d = await api("/api/admin/orders?keyword="+kw+"&status="+st+"&limit=80");
  var list = d.orders || [];
  var tb = document.getElementById("ordersTbody");
  if(!list.length){
    tb.innerHTML = "<tr><td colspan='7' style='text-align:center;color:var(--muted);padding:24px'>无匹配订单</td></tr>";
    return;
  }
  tb.innerHTML = list.map(function(o){
    var stHtml = "<span class='tag tag-warn'>待支付" + (o.lock_active?" (锁码中)":"") + "</span>";
    if(o.status === 1) stHtml = "<span class='tag tag-ok'>✓ 已支付</span>";
    else if(o.status === 2) stHtml = "<span class='tag tag-gray'>已超时</span>";
    else if(o.status === 3) stHtml = "<span class='tag tag-err'>已退款</span>";

    var cbHtml = "-";
    if(o.status === 1){
      if(o.notify_status === 1) cbHtml = "<span class='tag tag-ok'>已送达 (success)</span>";
      else cbHtml = "<span class='tag tag-err'>未确认 ("+o.notify_count+"次)</span><div style='font-size:11px;color:var(--err)'>"+esc(o.last_notify_error)+"</div>";
    }
    var acts = "<a class='btn btn-sm' target='_blank' href='/pay/"+encodeURIComponent(o.trade_no)+"'>收银台</a> ";
    if(o.status !== 1){
      acts += "<button class='btn btn-sm' onclick='manualComplete(\""+o.trade_no+"\", 0)'>手动补单</button>";
    } else {
      acts += "<button class='btn btn-sm' onclick='renotify(\""+o.trade_no+"\")'>重发回调</button>";
    }
    return "<tr>" +
      "<td style='white-space:nowrap'>" + fmtTime(o.created_at) + "</td>" +
      "<td class='mono'><b>" + esc(o.out_trade_no) + "</b><div style='color:var(--muted)'>LP: " + esc(o.trade_no) + " (PID:" + esc(o.pid) + ")</div></td>" +
      "<td>" + esc(o.account_name) + "</td>" +
      "<td><b>¥" + esc(o.real_money) + "</b>" + (o.float_cents>0 ? " <span class='tag tag-warn'>+0."+String(o.float_cents).padStart(2,"0")+"</span><div style='font-size:11px;color:var(--muted)'>原价 ¥"+esc(o.base_money)+"</div>" : "") + "</td>" +
      "<td>" + stHtml + (o.alipay_order_no ? "<div class='mono' style='color:var(--muted);margin-top:2px'>" + esc(o.alipay_order_no) + "</div>" : "") + "</td>" +
      "<td>" + cbHtml + "</td>" +
      "<td style='white-space:nowrap'>" + acts + "</td></tr>";
  }).join("");
}

async function manualComplete(tradeNo, billId){
  if(!billId && !confirm("确认已核实支付宝收款，手动将该订单标记为已支付并向下游发起回调？")) return;
  var d = await api("/api/admin/orders/complete", {method:"POST", body:JSON.stringify({trade_no:tradeNo, bill_id:billId||0})});
  alert(d.msg);
  loadOrders(); loadBills(); loadAll();
}
async function renotify(tradeNo){
  var d = await api("/api/admin/orders/renotify", {method:"POST", body:JSON.stringify({trade_no:tradeNo})});
  alert(d.msg);
  loadOrders();
}

async function loadBills(){
  var st = document.getElementById("billFilter").value;
  var d = await api("/api/admin/bills?match_status=" + encodeURIComponent(st));
  var list = d.bills || [];
  var tb = document.getElementById("billsTbody");
  if(!list.length){
    tb.innerHTML = "<tr><td colspan='7' style='text-align:center;color:var(--muted);padding:24px'>暂无流水记录</td></tr>";
    return;
  }
  tb.innerHTML = list.map(function(b){
    var mHtml = "<span class='tag tag-warn'>未匹配悬空</span>";
    if(b.match_status === "matched") mHtml = "<span class='tag tag-ok'>已匹配 " + esc(b.matched_trade_no) + "</span>";
    else if(b.match_status === "ignored") mHtml = "<span class='tag tag-gray'>已忽略(个人收款)</span>";
    var act = "";
    if(b.match_status === "unmatched"){
      act = "<button class='btn btn-sm btn-primary' onclick='bindBillPrompt("+b.id+", \""+b.amount+"\")'>关联订单补单</button> " +
            "<button class='btn btn-sm' onclick='ignoreBill("+b.id+")'>忽略</button>";
    }
    return "<tr>" +
      "<td>" + esc(b.trans_time_raw || fmtTime(b.trans_time)) + "</td>" +
      "<td>" + esc(b.account_name || ("#"+b.account_id)) + "</td>" +
      "<td><b style='color:var(--ok)'>+¥" + esc(b.amount) + "</b></td>" +
      "<td>" + esc(b.other_account) + "<div style='font-size:11.5px;color:var(--muted)'>" + esc(b.trans_memo) + "</div></td>" +
      "<td class='mono'>" + esc(b.alipay_order_no) + "</td>" +
      "<td>" + mHtml + "</td>" +
      "<td style='white-space:nowrap'>" + act + "</td></tr>";
  }).join("");
}

async function bindBillPrompt(billId, amt){
  var tno = prompt("将该笔 ¥" + amt + " 真实支付宝流水绑定到哪笔平台单号 (LP 20位单号)？\n提示：可先在「订单明细」复制对应订单的 LP 平台单号粘贴到此处：");
  if(!tno || !tno.trim()) return;
  await manualComplete(tno.trim(), billId);
}
async function ignoreBill(id){
  await api("/api/admin/bills/ignore", {method:"POST", body:JSON.stringify({id:id})});
  loadBills(); loadAll();
}

async function loadMerchants(){
  var d = await api("/api/admin/merchants?reveal=1");
  var list = d.merchants || [];
  document.getElementById("merchantsTbody").innerHTML = list.map(function(m){
    return "<tr>" +
      "<td class='mono'><b>" + esc(m.pid) + "</b></td>" +
      "<td>" + esc(m.name) + "</td>" +
      "<td class='mono'>" + esc(m.merchant_key) + "</td>" +
      "<td>" + (m.enabled ? "<span class='tag tag-ok'>启用</span>" : "<span class='tag tag-err'>停用</span>") + "</td>" +
      "<td><button class='btn btn-sm' onclick='rotateKey("+m.id+")'>重置密钥</button></td></tr>";
  }).join("");
}
async function addMerchantPrompt(){
  var pid = prompt("输入新商户 PID（例如 1002 用于 sub2api）：");
  if(!pid) return;
  var name = prompt("输入商户备注名称：", "sub2api");
  if(!name) return;
  var d = await api("/api/admin/merchants", {method:"POST", body:JSON.stringify({pid:pid, name:name, enabled:true})});
  if(!d.ok) alert(d.msg);
  loadMerchants();
}
async function rotateKey(id){
  if(!confirm("重置后需同步更新下游 new-api/sub2api 中的商户密钥，确认重置？")) return;
  var d = await api("/api/admin/merchants/rotate-key", {method:"POST", body:JSON.stringify({id:id})});
  if(d.ok) loadMerchants();
}
async function createTestOrder(){
  var money = prompt("输入测试订单金额（元）：", "0.01");
  if(!money) return;
  var d = await api("/api/admin/test-order", {method:"POST", body:JSON.stringify({money:money})});
  if(!d.ok){ alert(d.msg); return; }
  window.open(d.cashier_url, "_blank");
}

initApp();
</script>
</body>
</html>`
