# JeePay Go

基于 [JeePay](https://github.com/jeequan/jeepay) 的业务流程重新实现的 Go 支付网关，适合本地演示和后端练习。Go 1.23 及以上即可运行，服务只使用标准库。

## 当前迁移范围

| JeePay 模块 | Go 版 |
| --- | --- |
| 支付网关 | 统一下单、查单、关单、发起退款、查退款 |
| 运营与商户 | 创建商户和商户应用，为应用生成签名密钥，按应用隔离订单和退款 |
| 渠道 | `MOCK_PAY` 模拟支付与退款结果，核对渠道单号、金额、币种及状态 |
| 通知 | 事务出箱、异步签名通知、指数退避重试和事件 ID 去重 |
| 存储 | 单进程 JSON 快照，订单、退款与通知共用一次状态提交 |

网关沿用部分上游接口路径和字段名。签名、HTTP 方法、响应结构与数据模型采用本项目定义，接入旧客户端需适配。上游的现有数据库和后台前端未迁移。真实微信支付、支付宝、云闪付、聚合码、服务商模式、转账、分账和对账尚未实现。模拟渠道只用于演示。

## 启动与演示

在两个 PowerShell 7 终端分别进入项目根目录。准备两组不同的本地演示令牌，每组至少 32 个字符且不含空白。在两个终端执行以下命令并输入相同的值。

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

脚本创建商户和应用，验证相同商户订单号重试得到原支付单，模拟支付成功与全额退款，再查单确认状态为 `REFUNDED`。每次执行会创建新的演示数据。

```powershell
go test ./...
go vet ./...
go build ./cmd/jeepay
```

| 环境变量 | 说明 |
| --- | --- |
| `HTTP_ADDR` | 监听地址，默认 `127.0.0.1:9216` |
| `PAY_DATA_FILE` | 持久化文件，默认 `data/payments.json`。同一个文件只供一个网关进程使用 |
| `ADMIN_TOKEN` | 运营接口的 Bearer 令牌，至少 32 字符 |
| `MOCK_CHANNEL_TOKEN` | 模拟渠道回调的独立 Bearer 令牌，至少 32 字符 |
| `NOTIFY_URL` | 可选，运营端配置的固定通知地址。支持 HTTPS 和本地回环 HTTP。创建应用时设置 `"notify":true` 即可启用 |

存储采用单进程互斥锁、写入临时文件和同目录替换。快照含应用签名密钥，请保持数据目录仅当前运行账户可访问。应用密钥在创建应用时返回一次。演示令牌仅用于本地操作。

## 接口

| 方法与路径 | 凭据 | 主要参数 |
| --- | --- | --- |
| `GET /healthz` | 无 | 无 |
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
- `internal/httpapi` 负责 HTTP 路由和身份校验。
- `internal/pay` 负责业务状态、幂等和持久化。
- `internal/sign` 与 `internal/notify` 分别负责签名和通知投递。

业务参考 [JeePay 模块说明](https://github.com/jeequan/jeepay/blob/master/docs/project-structure.md)、[统一下单控制器](https://github.com/jeequan/jeepay/blob/master/jeepay-payment/src/main/java/com/jeequan/jeepay/pay/ctrl/payorder/UnifiedOrderController.java)和[上游接口说明](https://github.com/jeequan/jeepay-skills/blob/master/skills/jeepay-open-integration/references/bundle.md)。上游 JeePay 由河北计全科技有限公司维护。本项目按 [LGPL-3.0-only](LICENSE) 提供，随附 [GPL-3.0](COPYING.GPL-3.0) 正文。
