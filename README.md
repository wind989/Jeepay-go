# iPay | 商户支付网关

基于 [JeePay](https://github.com/jeequan/jeepay) 的业务流程，用 Go 实现商户接入、下单、查单、关单、退款和签名通知。完整部署使用 Gin、GORM、MySQL、Redis、RocketMQ 和 Docker Compose。支付与退款结果由 `MOCK_PAY` 渠道模拟。

## 当前迁移范围

| JeePay 模块 | Go 版 |
| --- | --- |
| 支付网关 | 统一下单、查单、关单、发起退款、查退款 |
| 运营后台 | 商户及应用的创建与查询、支付与退款订单、商户通知、模拟渠道结果录入 |
| 商户后台 | 按应用登录、应用信息、下单、查单、关单、申请退款和查看通知 |
| 付款人收银台 | 通过付款链接核对商户、订单说明和金额，模拟付款并查看结果 |
| 渠道 | `MOCK_PAY` 模拟支付与退款结果，核对渠道单号、金额、币种及状态 |
| 通知 | MySQL 事务出箱、RocketMQ 投递、签名通知、指数退避和稳定事件 ID |
| 存储 | MySQL 事务、应用维度的业务单号唯一索引、退款订单行锁 |
| 限流 | Redis 原子计数，按已通过验签的商户应用限制请求 |

网关沿用部分上游接口路径和字段名。签名、HTTP 方法、响应结构与数据模型采用本项目定义，接入旧客户端需适配。运营后台和商户后台按 [上游平台分工](https://github.com/jeequan/jeepay-ui) 适配了 Go 版已实现的业务。旧版 JeePay 数据库仍需单独适配。真实微信支付、支付宝、云闪付、聚合码、服务商模式、转账、分账和对账尚未实现。模拟渠道只用于演示。

## Docker Compose 启动

需要 Docker Engine 和 Docker Compose。第一次在 PowerShell 7 生成本地配置。此命令保留已有配置。

```powershell
if (-not (Test-Path -LiteralPath .env)) {
    $keys = 'MYSQL_ROOT_PASSWORD', 'MYSQL_PASSWORD', 'ADMIN_TOKEN', 'MOCK_CHANNEL_TOKEN'
    $keys | ForEach-Object {
        $_ + '=' + [Convert]::ToHexString([Security.Cryptography.RandomNumberGenerator]::GetBytes(32)).ToLowerInvariant()
    } | Set-Content -LiteralPath .env -Encoding utf8NoBOM
}
docker compose up -d --build --wait
```

启动过程初始化数据库结构、RocketMQ 主题 `ipay_notifications` 和消费组 `ipay_webhooks`。网关默认仅向本机开放 `127.0.0.1:9216`，数据库、缓存和消息服务通过 Compose 内部网络通信。`/healthz` 检查进程，`/readyz` 检查 MySQL 和 Redis。RocketMQ 暂时不可用时，待通知事件保存在 MySQL，网关继续处理交易。

### 浏览器操作

打开 [iPay 控制台](http://127.0.0.1:9216/)，选择 [运营后台](http://127.0.0.1:9216/manager/) 或 [商户后台](http://127.0.0.1:9216/merchant/)。后台页面随网关启动。

1. 用 `.env` 中的 `ADMIN_TOKEN` 登录运营后台。创建商户，再为该商户创建应用并保存页面给出的应用密钥。
2. 用应用 ID 和应用密钥登录商户后台。在「支付订单」新建订单。待支付订单可关单。
3. 在商户后台打开待支付订单详情，点击「生成付款链接」。链接自生成起有效 30 分钟。买家打开收银台后可直接点击「模拟付款」，商户后台刷新订单即可看到支付结果。
4. 在商户后台打开已支付订单并申请退款。回到运营后台，在对应退款详情用模拟渠道令牌录入结果。

两个后台使用独立的浏览器会话。商户后台只显示当前应用的订单、退款和通知。已有应用可使用创建时保存的应用密钥登录。

按默认 Compose 配置，付款链接只能从运行 iPay 的本机打开。收银台使用模拟渠道。

### 命令行演示

在演示所在终端设置 `.env` 中相同的两组令牌，运行支付和退款演示脚本。

```powershell
$env:ADMIN_TOKEN = Read-Host '输入 ADMIN_TOKEN'
$env:MOCK_CHANNEL_TOKEN = Read-Host '输入 MOCK_CHANNEL_TOKEN'
./scripts/demo.ps1
```

脚本创建商户和应用，验证相同商户订单号重试得到原支付单，模拟支付成功与全额退款，再查单确认状态为 `REFUNDED`。每次执行创建新的演示数据。`docker compose down` 停止服务并保留命名卷中的数据。

### 通知与限流联调

设置 `NOTIFY_URL` 后，创建商户应用时以 `"notify":true` 启用通知。真实联调地址由运营端统一配置，支持 HTTPS。本地环回 HTTP 用于演示。

完整栈回归脚本在网关的网络命名空间内临时启动一个模拟商户端点，检查并发下单、退款额度、Redis 限流和两次通知失败后重试成功。环境变量采用前一步设置的令牌。

```powershell
$env:NOTIFY_URL = 'http://127.0.0.1:9220/notify'
$env:APP_REQUESTS_PER_MINUTE = '60'
docker compose up -d --build --wait
python ./scripts/stack-smoke.py
```

在独立的测试用 Compose 项目中，运行 `python ./scripts/stack-smoke.py --broker-recovery` 可以演练故障恢复。脚本停止 Broker，确认 100 笔模拟支付的通知全部写入 MySQL，再启动 Broker，并在 150 秒窗口内核对商户回执和出箱状态。

Redis 对每个已验签应用固定窗口计数，满额返回 `429` 和 `Retry-After`。Redis 不可用时，启用限流的商户接口返回 `503`。订单状态变更和出箱记录在同一数据库事务提交。后台任务通过 `SKIP LOCKED` 领取到期记录，向 RocketMQ 发送事件 ID。消费者校验 MySQL 中的领取状态后发送签名通知，并持久化结果后确认消息。投递失败由数据库保存下一次尝试时间，重新经 RocketMQ 投递。接收方用事件 ID 去重，因为网络超时或节点故障可能导致同一事件重投。

通知到期后优先通过 RocketMQ 分发。MQ 消费和出箱补偿共用数据库中的投递租约和完成状态。

### 通知积压与恢复

网关每批最多预留 48 个事件，最多 8 路并发发布，未满批等待 100 毫秒。4 路长轮询各拉取最多 8 条，在 MySQL 事务内领取同批事件并写入租约，提交后每路至多并发发送 4 条。成功子集按事件 ID 和本批租约令牌条件更新，失败项按原有指数退避策略逐条保存。仅当处理结果已持久化或事件无需领取时确认消息。批内出现写回错误时暂不确认该批，重投时跳过已完成的事件。

超过 20 秒仍待投递的事件由补偿任务在同一事务中通过 FOR UPDATE SKIP LOCKED 选取并预占，每批最多 12 条，避免多个网关同时选取相同的待补偿事件。满批成功后等待 5 毫秒，未满批或遇到失败时等待 1 秒。单网关两条路径合计最多调度 28 个并发通知任务。默认每个目标主机最多 4 条 HTTP 连接，等待连接也计入 4 秒请求超时。对支持并发长连接的接收端，可先压测再设置 NOTIFY_MAX_CONNECTIONS（1 至 28）。该参数限制物理连接数，HTTP/2 连接可复用多个流。实例数增加时需评估商户容量、数据库总连接数和消息积压。租约只能限制并发处理，商户在成功响应前须按事件 ID 持久化去重，不能依赖通知顺序。

### 监控与验证

同时配置 MySQL、RocketMQ 和通知地址后，可用管理员 Bearer 凭据 GET /metrics 读取 Prometheus 文本。避免把管理员令牌写入仓库或前端。每次读取会查询共享出箱，建议从 15 秒抓取间隔起步。数据库响应超时时返回 503。每 5 秒的活动日志保留窗口增量，抓取不会清空累计计数。

| 指标 | 多实例解读 |
|---|---|
| ipay_outbox_pending、ipay_outbox_exhausted | 未完成且未耗尽、重试耗尽。共享数据库用 max 聚合，避免重复相加 |
| ipay_outbox_due_lag_seconds | 最早一次到期任务的逾期秒数，未到期为零。与原始订单创建时间不同 |
| ipay_outbox_delivered_total | 按 path 区分 mq 和 recovery。实例进程重启后计数重置，建议先按实例 rate 再求和 |
| ipay_outbox_published_total、ipay_outbox_failed_total、ipay_outbox_skipped_total | 各实例已发布消息、已记录失败、未获租约或无需处理的有效 ID 计数。不能当成独立订单数 |

在空白、一次性的 MySQL 测试库上运行批量租约集成测试。库名须以 ipay_test_ 开头。设置 IPAY_TEST_MYSQL_DSN 后执行 go test -count=1 ./internal/pay -run TestMySQLBatchLeases。未配置时自动跳过，测试会创建表并保留测试记录。切勿指向业务库。

本地 Compose 的专用 Broker 仅承载短事件 ID。deploy/rocketmq/broker.conf 将 maxMessageSize 设为 262144 字节，减少编码线程的直接内存开销。该限制对整个 Broker 生效，共享其他业务前需核实消息大小。修改配置后需重启 Broker，修改 Go 代码后需重新构建网关。若通知主要依赖补偿完成，请同时检查 Proxy 日志中的 OutOfDirectMemoryError 和消费确认速率。

### Go 单进程演示和旧数据迁移

安装 Go 1.26 或更新版本。在两个 PowerShell 7 终端进入项目根目录，输入相同的两组令牌后启动服务和运行演示。每组令牌至少 32 字符、无空白。

```powershell
$env:ADMIN_TOKEN = Read-Host '输入运营令牌'
$env:MOCK_CHANNEL_TOKEN = Read-Host '输入模拟渠道令牌'
```

在第一个终端启动网关。

```powershell
go run ./cmd/jeepay
```

在第二个终端执行演示脚本。

```powershell
./scripts/demo.ps1
```

未设置 `MYSQL_DSN` 时，单进程模式使用本地 JSON 快照。把旧快照迁入 MySQL 前，先停止旧进程并备份，再设置指向目标数据库的 `MYSQL_DSN`，运行 `go run ./cmd/jeepay migrate data/payments.json`。导入在一个事务内完成，遇到已有商户、应用、订单或退款主键时回滚。省略文件路径时只初始化数据库结构。

```powershell
go test ./...
go vet ./...
go build ./cmd/jeepay
```

| 环境变量 | 说明 |
| --- | --- |
| `HTTP_ADDR` | 监听地址，默认 `127.0.0.1:9216` |
| `MYSQL_DSN` | GORM 的 MySQL 连接串。使用 MySQL 时先执行 `migrate` |
| `PAY_DATA_FILE` | 单进程模式的本地快照，默认 `data/payments.json` |
| `REDIS_URL` | Redis 连接地址，设置后启用商户接口限流 |
| `APP_REQUESTS_PER_MINUTE` | 每个商户应用每分钟请求上限，默认 `600` |
| `NOTIFY_MAX_CONNECTIONS` | 每个通知目标的 HTTP 连接上限，默认 4，范围 1 至 28 |
| `ROCKETMQ_ENDPOINT` | RocketMQ 5 gRPC Proxy 地址，如 Compose 的 `broker:8081`。设置后要求 MySQL |
| `ROCKETMQ_TOPIC` / `ROCKETMQ_GROUP` | 通知主题、消费组，默认 `ipay_notifications` / `ipay_webhooks` |
| `ROCKETMQ_ACCESS_KEY` / `ROCKETMQ_SECRET_KEY` | 启用 RocketMQ ACL 时使用的凭据 |
| `ADMIN_TOKEN` | 运营接口的 Bearer 令牌，至少 32 字符 |
| `MOCK_CHANNEL_TOKEN` | 模拟渠道回调的独立 Bearer 令牌，至少 32 字符 |
| `NOTIFY_URL` | 可选，运营端配置的固定通知地址。支持 HTTPS 和本地回环 HTTP。创建应用时设置 `"notify":true` 即可启用 |

应用密钥在创建应用时返回一次。MySQL、旧快照及其备份包含签名密钥，应限制访问。Compose 为单机本地部署，生产接入需要配置实际支付渠道、数据库备份、组件访问控制及 TLS。

## 接口

| 方法与路径 | 凭据 | 主要参数 |
| --- | --- | --- |
| `GET /healthz` | 无 | 无 |
| `GET /readyz` | 无 | 无 |
| `POST /admin/merchants` | 运营令牌 | `mchNo`、`name` |
| `POST /admin/merchants/{mchNo}/apps` | 运营令牌 | `appId`、`name`、可选 `notify` |
| `POST /api/pay/unifiedOrder` | 应用签名 | `mchOrderNo`、`amount`、`subject`、可选 `currency` 和 `wayCode` |
| `GET /api/pay/query` | 应用签名 | `payOrderId` 或 `mchOrderNo`，任选其一 |
| `POST /api/pay/close` | 应用签名 | `payOrderId` |
| `POST /api/refund/refundOrder` | 应用签名 | `payOrderId`、`mchRefundNo`、`refundAmount`、可选 `reason` |
| `GET /api/refund/query` | 应用签名 | `refundOrderId` 或 `mchRefundNo`，任选其一 |
| `POST /channel/mock/payment` | 渠道令牌 | `payOrderId`、`channelOrderId`、`amount`、`currency` |
| `POST /channel/mock/refund` | 渠道令牌 | `refundOrderId`、`refundAmount`、`succeeded` |

POST 请求使用 JSON，金额使用整数分，币种默认 `CNY`，支付方式默认 `MOCK_PAY`。成功响应为 `{"code":"OK","data":...}`，参数、鉴权、资源不存在和状态冲突分别返回 HTTP 400、401、404 和 409。

应用签名使用 `HMAC-SHA256`。参与签名的内容按下列顺序用换行符 `LF` 连接，末尾无换行，使用应用密钥原字符串的 UTF-8 字节作为密钥。

1. 常量 `jeepay-merchant-v1`
2. 应用 ID
3. Unix 秒级时间戳
4. HTTP 方法
5. 请求路径（保留 URL 百分号编码）
6. 原始查询字符串（去掉开头的问号，保留原顺序）
7. 请求体原始字节的 SHA-256（小写十六进制。GET 使用空字节串）

请求头为 `X-App-Id`、`X-Timestamp`、`X-Signature`，签名同样用小写十六进制。服务器接受前后五分钟内的时间戳。退款发起会预留额度，失败释放，累计成功退款金额等于原支付金额时，支付单变为 `REFUNDED`。

通知使用 HTTP POST，签名字段依次为常量 `jeepay-notify-v1`、应用 ID、时间戳、事件 ID、请求体 SHA-256，密钥和签名编码与商户请求一致。接收方需要核验签名和时间戳，并以 `X-Event-Id` 去重。HTTP 2xx 表示接收成功，失败最多发送六次（含首次）。当前所有启用通知的应用共用配置中的目标地址。

## 源码与许可

- `cmd/jeepay` 负责配置、启动和退出。
- `internal/httpapi` 负责 Gin 路由、身份校验和接口响应。
- `internal/pay` 负责业务状态、幂等和持久化。
- `internal/sign`、`internal/ratelimit` 和 `internal/notify` 负责签名、Redis 限流和通知投递。

业务参考 [JeePay 模块说明](https://github.com/jeequan/jeepay/blob/master/docs/project-structure.md)、[统一下单控制器](https://github.com/jeequan/jeepay/blob/master/jeepay-payment/src/main/java/com/jeequan/jeepay/pay/ctrl/payorder/UnifiedOrderController.java)和[上游接口说明](https://github.com/jeequan/jeepay-skills/blob/master/skills/jeepay-open-integration/references/bundle.md)。上游 JeePay 由河北计全科技有限公司维护。本项目按 [LGPL-3.0-only](LICENSE) 提供，随附 [GPL-3.0](COPYING.GPL-3.0) 正文。
