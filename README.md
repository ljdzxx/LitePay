# LitePay — 基于第一性原理的个人支付宝官方账单免签网关

`LitePay` 是一个专为个人/个体收款设计的**单二进制 Go 轻量支付宝聚合轮询网关**，100% 兼容标准彩虹易支付协议（`/submit.php`、`/mapi.php`、`/api.php?act=order`、`/api/pay/query`），可同时为 `new-api` 与 `sub2api` 提供零改代码接入、全局统一防撞单锁码。

---

## 核心设计（解决传统第三方免签平台掉线与丢单病根）

1. **收款出码与查账真相源彻底解耦**
   - **前端出码**：直接使用你的个人/商家静态收钱码（`https://qr.alipay.com/fkx...`）。无转账备注风控警告，支持用户领碰一下支付券、银行卡/花呗付款，零手续费。
   - **后端查账**：完全抛弃脆弱的网页 Cookie 爬虫与异地省份代理 IP，直接通过 RSA2 公私钥调用支付宝开放平台官方免费的 **`alipay.data.bill.accountlog.query`（账务流水查询）** 接口，永久有效、永不掉线。
2. **出码前健康心跳熔断（Pre-flight Circuit Breaker）**
   - 单进程内置协程监督器，新增/启用通道自动拉起轮询协程（无需手工维护外部守护脚本）。
   - 有待付订单时每 **3 秒**高频查账，空闲时每 **45 秒**做存活探针；一旦某支付宝号连续 2 次查账异常，**自动熔断从轮询池摘除**并推送 Webhook 告警，绝不把新订单发给“瞎了”的通道。
3. **跨账号优先原价 + 自动微幅递增锁码（策略 A）**
   - 数据库唯一部分索引 `UNIQUE(account_id, real_money_cents, lock_active)` 保证原子互斥。
   - 多账号加权轮询：若账号 A 的 `¥100.00` 正在锁定中，优先调度账号 B 的 `¥100.00`（仍为原价！）；仅当池内所有健康账号的 `¥100.00` 均被占用时，自动微幅递增至 `¥100.01`、`¥100.02`（默认上限 `+0.20` 元），收银台高亮提示精确金额，支付完成或超时立即释放锁位。
   - 原生满足 `new-api`（`GET /api.php?act=order` 尾差折算入账）与 `sub2api`（`EasyPay` 实付金额尾差自动折算入账）的安全校验规范。
4. **永不自动删单 + 悬空流水隔离池（Unmatched Ledger）**
   - 永不清理超时/未付订单；后台支持一键通搜商户单号（`USR...` / `sub2_...`）、平台 20 位单号、支付宝流水号。
   - 所有进入支付宝余额的流水均归档至 `alipay_bills`；若买家超时后才付款或手滑输错金额，流水自动进入后台**「未匹配悬空流水池」**，点击「关联订单补单」即可一键绑定并触发下游回调。
5. **可选双保险：安卓备用机通知栏毫秒级推送（`/api/push/alipay`）**
   - 支持 SmsForwarder 通过 HMAC-SHA256 签名实时推送收款通知实现 0.5 秒到账，与官方账单 API 幂等互补。

---

## 快速部署指南

### 1. 支付宝开放平台准备（每个收款支付宝号 3 分钟配置一次，永久有效）
1. 用收款支付宝扫码登录 [支付宝开放平台](https://open.alipay.com/) → 控制台 → 创建 **网页/移动应用**（个人实名账号即可创建自用上线）。
2. 在应用「产品绑定 / 功能列表」中添加免费的 **「账务流水查询」** 能力（无需营业执照）。
3. 在「开发设置」配置接口加签方式（**公钥模式 RSA2**），获取：
   - **应用 APPID**
   - **应用私钥**（单行 Base64 或 PEM 均可）
   - **支付宝公钥**（注意复制开放平台生成的“支付宝公钥”，而非你自己的应用公钥）
4. **重要确认**：收款支付宝 App 内**关闭“余额自动转入余额宝”**（确保收钱码收款直接进入支付宝余额，账务流水 API 即可秒级查到）。

### 2. 配置 `.env` 与一键发布（`deploy.sh`）

```bash
git clone git@github.com:ljdzxx/LitePay.git /opt/litepay
cd /opt/litepay

# 方式 A：手动复制并编辑 .env
cp .env.example .env
vim .env

# 方式 B：直接执行 deploy.sh（若不存在 .env 会自动基于 .env.example 生成随机高强度密钥）
chmod +x deploy.sh

# 单独构建镜像：
./deploy.sh build

# 启动/更新容器并自动等待健康检查：
./deploy.sh up

# （或一键构建并启动：./deploy.sh deploy 或 ./deploy.sh up --build）
```

> 说明：程序同时支持在裸机直接读取当前目录下的 `.env` 文件（也可通过 `LITEPAY_ENV_FILE` 指定路径），以及通过 `docker-compose.yml` 的 `env_file: .env` 注入容器环境。

### 3. 配置 Nginx 反代（`litepay.jucodex.com`）

项目已内置与现有 `jucodex.com` 架构一致（含 HTTP/2、HTTP/3 QUIC、0-RTT 防重放与同机 `localhost-litepay` 内部入口）的 Nginx 配置示例 `deploy/nginx/litepay.jucodex.com.conf`：

```bash
sudo mkdir -p /var/log/nginx/litepay.jucodex.com
sudo cp deploy/nginx/litepay.jucodex.com.conf /etc/nginx/conf.d/litepay.jucodex.com.conf
sudo nginx -t && sudo systemctl reload nginx
```

然后浏览器打开管理后台：`https://litepay.jucodex.com/admin`（输入 `.env` 中的 `LITEPAY_ADMIN_TOKEN`）。

### 4. 对接 `new-api` 与 `sub2api`

1. 在 LitePay 后台「支付宝轮询池」添加收款码（如 `LQQ`、`LJ`），填入静态收款码链接 `https://qr.alipay.com/fkx...`（或直接上传收款码截图自动识别）以及开放平台 `APPID` / `应用私钥` / `支付宝公钥`，保存后点击**「验活」**确认显示 `✓ 健康在线`。
2. 在 LitePay 后台「商户接入」复制商户 `PID` 与 `Key`（可为 `new-api` 设 `PID=1001`、为 `sub2api` 新增 `PID=1002`）：
   - **`new-api` 后台**：`系统设置 → 支付设置 → 易支付设置`
     - 支付地址：`https://litepay.jucodex.com`
     - 查单接口：**`GET /api.php?act=order`**（务必选此项，以支持 `+0.01` 微幅递增金额自动按实付折算入账）
     - 商户 ID / 商户密钥：填入 `1001` 及对应密钥
     - 支付方式：勾选 `支付宝`
   - **`sub2api` 后台**：`系统设置 → 支付提供商 → EasyPay`
     - 接口地址 (`apiBase`)：`https://litepay.jucodex.com`
     - 商户号 (`pid`) / 密钥 (`pkey`)：填入 `1002` 及对应密钥

---

## `.env` 配置项说明

详见 [`.env.example`](./.env.example)：

| 变量名 | 示例/默认值 | 说明 |
| --- | --- | --- |
| `LITEPAY_HOST_BIND` | `127.0.0.1:18080` | Docker 映射到宿主机的监听地址（供本机 Nginx 反代） |
| `LITEPAY_LISTEN` | `0.0.0.0:18080` | 服务进程内部 HTTP 监听地址 |
| `LITEPAY_DB_PATH` | `/app/data/litepay.db` | SQLite 数据库文件路径（WAL 模式） |
| `LITEPAY_PUBLIC_BASE_URL` | `https://litepay.jucodex.com` | 对外公网 HTTPS 基础地址 |
| `LITEPAY_ADMIN_TOKEN` | 随机高强度字符串 | `/admin` 控制台登录密钥 |
| `LITEPAY_SECRET_KEY` | 32 位以上主密钥 | 数据库内应用私钥与商户密钥 AES-256-GCM 静态加密密钥 |
| `LITEPAY_ORDER_TTL_SEC` | `300` | 订单收款码锁定有效时长（秒，默认 5 分钟） |
| `LITEPAY_LATE_GRACE_SEC` | `120` | 卡点超时后无冲突延迟付款自动匹配宽限期（秒） |
| `LITEPAY_MAX_FLOAT_STEPS` | `20` | 同金额并发满载时最大微幅递增步数（`20` 即最多 `+0.20` 元） |
| `LITEPAY_POLL_ACTIVE_SEC` | `3` | 有待支付订单时的账单轮询间隔（秒） |
| `LITEPAY_POLL_IDLE_SEC` | `45` | 空闲时的通道健康探针心跳间隔（秒） |
| `LITEPAY_HEALTH_FAIL_THRESHOLD` | `2` | 连续几次查账失败触发自动熔断摘除 |
| `LITEPAY_ALERT_WEBHOOK_URL` | 空 | 通道熔断或回调失败时的告警 Webhook 地址 |
