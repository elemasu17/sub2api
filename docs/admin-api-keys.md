# 管理员 API 密钥

受限管理员密钥用于自动化管理指定资源。它与调用模型使用的用户 API Key 不同，也不等同于管理员登录会话。通过请求头 `x-api-key` 使用。默认采用受限模式：只有权限目录明确登记的接口和操作才会开放，新增接口不会自动继承权限。确需旧版完整管理能力时，可显式开启下述全权兼容模式。

## 创建与配置

管理员登录后，在「系统设置 → 安全」的管理员访问密钥区域创建密钥。权限目录和分组加载成功后才能创建。

1. 填写名称、备注、到期时间及允许的 IP/CIDR。到期时间使用本地时间，留空表示永不过期；IP 列表留空表示不限制来源 IP。
2. 添加资源规则，分别选择操作、分组、账户类型和平台。新建规则不勾选任何操作或账户类型，全站权限也全部关闭。
3. 按需独立勾选全站权限，保存后立即复制完整密钥。完整密钥仅在创建或轮换的当前响应中出现，关闭展示后不能从列表重新读取。

创建、更新、停用/启用、轮换、撤销和删除记录均沿用系统二次验证流程；是否弹出验证由系统的 step-up 配置和当前授权状态决定。密钥生命周期接口只接受管理员 JWT 会话，受限密钥不能管理自身或创建其他管理员密钥。

已有旧版全权密钥时，页面显示兼容折叠区，可轮换或删除。页面不再提供新建旧版单一密钥的入口；新密钥可选择受限模式或需确认的全权兼容模式。

## 全权兼容模式

每枚密钥可单独开启「全权访问（兼容旧版管理员 Key）」，默认关闭。开启前弹窗说明影响，必须输入确认文字；取消不会改变授权。关闭后恢复原资源规则，启用全权期间这些规则只保留配置、不参与限制。

- 全权模式使用原管理处理器及完整响应，可访问全部管理资源和未来新增的管理接口，包括敏感数据、账户及财务配置。它不是普通权限目录的「全选」。
- `policy.full_access` 控制模式。创建全权密钥或从受限切换到全权时，请求必须显式携带 `confirm_full_access: true`；服务端检查确认，确认值不保存为授权。
- 密钥管理接口始终只接受管理员 JWT 会话。系统启用 step-up 时，要求二次验证的接口继续拒绝机器密钥；全权模式不会绕过这些要求，也不替代模型调用使用的用户 API Key。
- 有效期、来源 IP、启停、轮换、永久撤销、按 Key 限流及审计继续生效。审计包含全权状态，模式修改记录变更前后状态。
- 并发编辑可能返回 `ADMIN_KEY_CONFLICT`，应重新读取当前配置后编辑，不要盲目覆盖。相同幂等键跨密钥或授权策略重用会冲突，不能重放其他权限下的结果或重复执行财务操作。

## 自动化查询与操作权限

以下账户权限均放在资源规则中，按同一规则的分组、账户类型和平台校验；分组权限只按分组和平台校验。升级不会给已有密钥自动增加这些权限。

| 权限 | 用途 |
| --- | --- |
| `accounts.identity.read` | 账户邮箱、套餐、订阅到期及创建时间；列表/详情仍需 `accounts.read` |
| `accounts.usage.read` | 单个及批量账户额度查询、主动刷新，以及列表/详情中的周额度快照；可读取累计账户费用 |
| `accounts.stats.read` | 单个/批量今日统计与历史统计，包含请求数、Token 和费用；可读取累计账户费用 |
| `accounts.options.write` | 创建 OpenAI OAuth 账户时写入已列明的身份和连接选项 |
| `accounts.rate.write` | 创建/修改账户计费倍率 |
| `groups.list.read` | 所选分组的 ID、名称、平台与状态，不含费率或模型配置 |
| `groups.capacity.read` | 所选启用分组的容量；统计整个分组，不按账户类型裁剪 |
| `openai.quota.read` | OpenAI 额度、点数及重置次数查询和展示快照刷新 |
| `openai.quota.reset` | 执行 OpenAI 上游额度重置，可能消耗可用次数 |
| `claude.resets.read` | 查询 Claude OAuth 账户的剩余重置次数、到期时间和可清除窗口；只读，不消耗次数。兑换不对受限密钥开放 |
| `openai.referrals.read` | 查询邀请资格与名额并刷新展示快照 |
| `openai.referrals.invite` | 实际发送邀请；不由邀请查询权限附带授予 |

`openai.tokens.refresh` 是独立的**全站权限**：仅刷新调用方提交的 OpenAI 令牌并返回新令牌，不读取服务器已有账户凭证。指定代理必须存在、启用且未过期；无效代理不会静默回退为直连。它与 `accounts.refresh`（刷新已保存的授权账户凭证）不同。

`openai.oauth.authorize` 是 OAuth 流程的独立全站权限，涵盖生成授权链接、兑换授权码，以及导出前的 `POST /openai/session-subscription`。订阅核验仅使用调用方提交的 access token 和工作区读取实时上游订阅，不接收 refresh token、代理覆盖或已有账号 ID，不读取服务器中其他账号的凭据。结果只含订阅标识、观测状态/时间和请求绑定，不包含账号身份或原始响应；审计省略整份请求体。详细契约见 [OpenAI 生命周期协议](SCOPED_OPENAI_LIFECYCLE.md#oauth-authorization)。

账户列表接受 `group` 筛选，省略或 `group=` 表示不指定分组，`-1` 表示未分组；筛选不会扩大授权范围。分页返回 `items/total/page/page_size/pages`。周额度是当前快照（`codex_usage_updated_at`、`codex_7d_used_percent`、`codex_7d_reset_at`），不是历史事件记录；缺失不伪装为零用量。

批量查询一次接受 1 至 100 个账户 ID，先验证所有账户范围，再读取统计、缓存或访问上游。混入未授权账户时整批拒绝。受限 OpenAI 额度刷新只调用额度查询接口，不发送模型探测请求。只读额度权限不授权消耗重置次数、发送邀请或恢复账户状态及调度。影子账户借用母账户凭证时，母账户也必须有对应操作权限。重置或发送邀请后的响应仍分别检查额度或邀请读取权限，身份信息另行验权；响应不会返回完整凭证、任意 `extra` 或原始上游错误。

`accounts.options.write` 仅开放创建 OpenAI OAuth 账户时的 `extra.email`、`openai_oauth_responses_websockets_v2_mode`、`openai_oauth_responses_websockets_v2_enabled` 和 `openai_long_context_billing_enabled`，不能任意写入 `extra`、额度快照、影子关系或声明隐私设置成功。为兼容已有客户端，字符串 `privacy_mode` 入参会被移除，隐私状态仍由服务端原流程确认。创建倍率独立需要 `accounts.rate.write`，写入凭证及身份元数据仍遵循对应凭证权限。

## 账户规则如何匹配

对于同一项账户操作，一条规则内部必须同时满足以下条件（AND）：

- 该操作出现在 `permissions` 中。
- 账户类型出现在 `account_types` 中。空列表表示没有账户操作权限，而非所有类型。
- `platforms` 为空，或者账户平台命中其中一项。
- 已分组账户至少命中一个所选分组，或规则启用了 `all_groups`；未分组账户必须显式启用 `include_ungrouped`。

多条规则之间是 OR：任一完整规则允许该项操作即可。不能将一条规则中的账户类型、另一条规则中的分组或平台拼起来授权。不同操作会分别检查其所需权限；写入凭证、修改网络、状态、调度、模型和分组关联不是「编辑名称与备注」的附带能力。

`all_groups` 包含未来新增的分组，但不自动包含未分组账户。新建账户的每个目标分组、以及调整关联时新增或移除的目标分组，还必须通过对应操作的分组检查。

**共享账户仍是一个账户资源。** 账户关联多个分组时，命中其中一个授权分组可能允许对该账户执行已授权操作。改凭证、改状态、刷新或删除会影响所有使用该账户的分组。界面会明确提示这一点；请按共享影响授予操作。受限账户响应只返回允许读取的分组关联，不代表该账户没有其他关联。

### Codex 号池的完整分组读取

普通受限密钥保持上述匹配和裁剪语义。对需要核对账号全部成员组的 OpenAI OAuth 调用方，管理员可在创建或更新受限密钥时显式提交 `policy.require_complete_group_read=true`。编辑界面会标明并保留这个限制。已有严格密钥不能切换到全权，也不能清除此字段。未识别此字段的旧客户端仍可停用密钥，服务端会保留原策略。重新启用必须提交完整策略。

- 只允许一条含 `accounts.read` 的规则，用明确、非空的组 ID 集合定义边界。每条规则均须限定平台 `openai`、类型 `oauth`，分组必须落在读边界内，禁用全组和未分组。全站权限只能为空或单独保留 `openai.oauth.authorize`。
- 账号必须有组且所有实际成员组均获准读取。跨界、未分组或不符合平台及类型的账号从列表计数、搜索和分页中排除，详情按 404 处理。批量事件和统计混入不可见账号时整批拒绝。历史事件与计量分层还需核对发生时的组权限，当前成员关系不能替代该检查。
- 每个动作继续独立授权。假设可读甲、乙两组，仅甲有状态权限，甲乙共享账号允许按原有状态权限处理，乙单组账号没有状态权限。甲与边界外丙共享的账号整体不可访问。分组变更还要授权涉及的关联，不能清空最后一组。身份、额度、统计和组列表分别授予，新增读取权限不会附带写入或恢复权限。
- 有导入权限的严格密钥可在 `GET /api/v1/admin/accounts/import/codex-session/capabilities` 的 `data.complete_group_read_ids` 回读读边界。普通密钥省略该字段，旧策略序列化及幂等指纹不变。启用前排空写入并隔离未决导入，核对策略、成员组及能力响应后再更新 GW 的 `SUB2API_COMPLETE_GROUP_READ_SCOPE`，禁止跨指纹重放。受限 404 保留对账。
- 旧版程序会忽略严格字段。回退前先停止依赖该策略的调用，停用严格密钥或在受控维护窗口按同次备份成对恢复旧策略与 GW 指纹，复核后再恢复调用。不得在严格策略仍生效时直接切回旧程序。

## 分组模型是实际准入限制

`groups.models.read` 和 `groups.models.write` 是资源规则中的独立权限。它们按同一规则的分组与平台检查，账户类型不限制整个分组的配置，也不要求同时授予账户操作或全站权限。

此处修改的是上游 `model_allowlist`，会影响整个分组可调用的模型，不能当作只改变前端展示的列表。写接口只允许单独提交 `model_allowlist`，不能借此修改费率等其他分组设置。只授予分组模型读取时，响应仅提供分组 ID、名称、平台和模型白名单；授予全站 `groups.read` 后才可读取完整分组配置。

读取指定分组的候选模型须有该分组的读取授权，或者全站 `groups.read`。读取默认模型候选（分组 ID 为 `0`）须独立授予 `models.defaults.read`。

## 全站权限和响应边界

`global_permissions` 与资源规则独立，不受所选分组或账户类型约束。例如 `users.read`、`dashboard.read`、`payment.read` 可读取全站相应数据。选择某个分组不会将这些权限限制为该分组；反过来，选择分组也不会隐式获得这些权限。

权限目录按接口与 HTTP 方法精确登记。当前不提供 `payment.mark_paid` 或退款预览权限；不要把退款、取消订单、重新履约等其他权限当作这些动作的替代。

受限响应按用途收窄：

- 账户读取返回基本管理信息和模型映射，不返回 OAuth token、API 密钥、任意 `extra` 或完整凭证。`accounts.credentials` 是写入权限，不提供读取凭证的能力。
- 代理候选包含 ID、名称、协议、主机、端口、状态与到期时间，不包含代理认证用户名或密码。
- 用户资料采用字段白名单；联系方式需要 `users.read`，余额字段需要 `users.balance.read`，分组配置字段需要 `groups.read`。用户响应不嵌入订阅和用量关联数据，这些能力由各自接口及权限控制。
- 订阅响应不嵌入用户、分配管理员或完整分组；仅有订阅或平台额度写权限时，成功响应只确认资源 ID，不附带独立读取权限的数据。
- 用量记录仅返回请求自身的用量、计费快照及关联 ID，不嵌入用户 API Key、账户凭证或用户财务资料。优惠码使用记录及公告阅读记录也只返回记录字段与用户 ID。
- 请求错误详情等敏感运维数据有单独权限。全站读取权限仍可能包含业务敏感数据，应只授予任务确实需要的项。

## 密钥存储、轮换与撤销

完整密钥由随机字节生成，数据库保存 SHA-256 摘要及用于展示和定位的前缀，不保存可供重显的完整密钥。客户端应把密钥放入密钥管理器或运行环境的秘密变量中。

停用可再次启用；到期或不符合允许 IP 的密钥不能认证。轮换立即使旧密钥失效并返回一次性新密钥。永久撤销不可恢复。只有已撤销密钥才可以删除列表记录；删除只移除管理列表展示，历史操作记录继续保留。

编辑时若没有修改到期时间，前端会保留服务端原始值，避免将秒数、微秒或时区信息截断。

## 代理查询与自动选择

`proxies.read` 是全站权限，与账户的 `accounts.network` 分开。前者用于获取安全候选信息，后者控制为授权账户设置接入地址、代理与连接选项。

- `GET /api/v1/admin/proxies` 使用 `page`、`page_size` 和 `search`，默认每页 50，最多 100。
- `GET /api/v1/admin/proxies/all` 为兼容客户端返回数组；显式传入分页参数时按分页查询，分页信息在 `X-Total-Count`、`X-Page`、`X-Page-Size` 和 `X-Total-Pages` 响应头中。
- `/proxies/all` 未传分页参数时，从全池重新随机抽样最多 50 个候选，不排除已被账户使用的代理；响应设置 `Cache-Control: no-store`。
- `ids` 可回显已选代理，一次最多 100 个不同 ID，按请求顺序返回实际存在的记录。

受限账户写入与 Codex 导入支持 `proxy_mode`：`direct`（直连）、`specified`（正数 `proxy_id`）、`random`（随机）、`least_used`（最少使用）。自动选择由服务端在账户写事务内从启用且未过期的代理中完成，无可用代理则失败。自动模式不能同时指定正数 `proxy_id`；旧字段 `random_proxy: true` 兼容随机模式，不能与其他模式冲突。随机候选查询与写入时自动选择是两个独立行为。

## Codex 会话导入

受限密钥可使用 `POST /api/v1/admin/accounts/import/codex-session`，但不会回退到全权管理员导入流程。

- 必须明确提供 `group_ids`；新账户固定为 `openai` 平台、`oauth` 类型，目标分组逐一检查。
- 新建需要 `accounts.create`、`accounts.credentials` 和 `accounts.schedule`。更新匹配账户会重新检查当前资源和对应写权限；调整关联还需要 `accounts.groups`。
- `base_url`、代理、指纹或 WebSocket 连接配置需要 `accounts.network`；`model_mapping` 需要 `accounts.models.write`。
- `POST /api/v1/admin/accounts/:id/models/sync-upstream` 使用 `accounts.models.write`，并再次按账户的分组、平台和类型规则校验；它只同步该账户的上游模型能力，不授予读取其他账户或全局模型目录的权限。
- `credential_extras` 只接受独立授权的 `base_url`、`model_mapping`；`extra` 只开放已登记的 Codex 指纹及 WebSocket 选项，不支持任意字段透传或跳过混合渠道风险检查。
- 导入只按当前条目的身份查询受限候选，响应不返回候选凭证。更新已有账户时仍会在写入阶段重验身份与权限。

## API 示例

以下域名、密钥、JWT、ID 和会话内容均为占位符。通用成功响应使用系统现有响应封装。

管理员会话创建受限密钥（如系统要求 step-up，应先完成当前二次验证流程）：

```bash
curl 'https://example.invalid/api/v1/admin/settings/admin-api-keys' \
  -H 'Authorization: Bearer <ADMIN_JWT>' \
  -H 'Content-Type: application/json' \
  --data '{
    "name": "只读 OAuth 工具",
    "description": "读取指定分组的 OpenAI OAuth 账户",
    "enabled": true,
    "expires_at": null,
    "allowed_ips": ["192.0.2.10/32"],
    "policy": {
      "rules": [{
        "permissions": ["accounts.read"],
        "group_ids": [123],
        "all_groups": false,
        "include_ungrouped": false,
        "account_types": ["oauth"],
        "platforms": ["openai"]
      }],
      "global_permissions": []
    }
  }'
```

使用受限密钥读取账户：

```bash
curl 'https://example.invalid/api/v1/admin/accounts?page=1&page_size=20' \
  -H 'x-api-key: <SCOPED_ADMIN_KEY>'
```

已授予所选分组的 `groups.models.write` 后，单独更新其模型白名单：

```bash
curl -X PUT 'https://example.invalid/api/v1/admin/groups/123' \
  -H 'x-api-key: <SCOPED_ADMIN_KEY>' \
  -H 'Content-Type: application/json' \
  --data '{"model_allowlist":{"enabled":true,"models":["<MODEL_ID>"]}}'
```

具备上述导入所需权限后，新建 Codex OAuth 账户并由服务端随机选择代理：

```bash
curl 'https://example.invalid/api/v1/admin/accounts/import/codex-session' \
  -H 'x-api-key: <SCOPED_ADMIN_KEY>' \
  -H 'Content-Type: application/json' \
  --data '{
    "content": "<CODEX_SESSION_CONTENT>",
    "name": "导入账户",
    "group_ids": [123],
    "update_existing": false,
    "proxy_mode": "random"
  }'
```

生命周期接口位于 `/api/v1/admin/settings/admin-api-keys`：`GET` 列表及目录、`POST` 创建、`PUT /<KEY_ID>` 更新、`POST /<KEY_ID>/rotate` 轮换、`DELETE /<KEY_ID>` 永久撤销、`DELETE /<KEY_ID>/record` 删除已撤销记录。更新请求包含完整配置与策略；不要将未提交字段当作保持原值的 PATCH 语义。

## 受限账号短窗统计

`POST /api/v1/admin/accounts/pool-metrics/batch` 供管理端批量核对本站入账、流式首字和当前运行阻断。只读本地 PostgreSQL，无上游调用、调度变更或共享响应缓存。基本统计复用既有库表。随管理 API 注册，独立于调度开关。当前仅有本地实现及合成验证。

### 调用与权限

使用现有管理面认证。受限管理密钥须在同一条 `accounts.stats.read` 规则内匹配每个账号的类型、平台及分组。单有 `accounts.usage.read`、`accounts.read` 或 `openai.quota.read` 无法进入该路由。每批在同一只读可重复读快照先核对全部账号，再聚合。任一 ID 不存在、已软删或越权，整批返回相同的 404，不能用它确认删号。

```json
{"account_ids":[7,9],"as_of":"2026-12-19T00:00:00Z"}
```

- 传入 1 至 100 个正整数，去重前计数，响应按首次出现顺序排列。请求体上限 4096 字节。
- 日常轮询可省略 `as_of`，取服务端接收时刻。指定时传带时区的 RFC 3339，须在服务器最近 24 小时内，不能超前。示例为固定时间，仅便于理解。实际使用时替换为近期时间。响应统一为 UTC，按 PostgreSQL 微秒精度向下截断。
- 成功为 HTTP 200，`{code: 0, message: "success", data: {as_of, accounts}}`。每个账号包含 `account_id`、`revision`、`windows` 和可选 `runtime`。无入账的已授权账号也有四个窗口。只返回账号汇总，不返回请求、用户、密钥、订单、上游响应、原始路径或错误内容。

### 读数

固定四窗依次为 15、60、360、1440 分钟。取 `usage_logs.created_at` 位于 `[as_of − minutes, as_of)` 的入账行。窗口重叠，不能相加。影子号与母号各按自身 ID 单独统计。以下为单个窗口示例。

```json
{
  "minutes": 60,
  "rows": 4,
  "stream_rows": 4,
  "ttft_count": 2,
  "ttft_sum_ms": 400,
  "ttft_missing": 1,
  "ttft_zero": 1,
  "ttft_negative": 0,
  "ttft_mean_ms": 200,
  "ttft_p50_ms": 200,
  "ttft_p95_ms": 290,
  "ttft_histogram": [1,1,0,0,0,0,0],
  "cost_usd": "6.00000000000000",
  "latest_minute": "2026-12-18T23:56:00Z",
  "complete": true,
  "strata_complete": true,
  "strata": [{
    "group_id": 1,
    "requested_model": "gpt-6-astra",
    "sent_model": "gpt-6-luna",
    "response_model": "gpt-6-luna",
    "protocol": "responses_http",
    "stream": true,
    "ttft_mode": "unknown",
    "rows": 4,
    "stream_rows": 4,
    "ttft_count": 2,
    "ttft_sum_ms": 400,
    "ttft_missing": 1,
    "ttft_zero": 1,
    "ttft_negative": 0,
    "ttft_mean_ms": 200,
    "ttft_p50_ms": 200,
    "ttft_p95_ms": 290,
    "ttft_histogram": [1,1,0,0,0,0,0],
    "cost_usd": "6.00000000000000"
  }]
}
```

- `rows` 含所有入账行，`stream_rows` 只计流式。流式且 `first_token_ms > 0` 计入 `ttft_count`、总毫秒、均值和连续分位数。流式缺值、零、负值单列，四类之和等于流式数。无有效样本时均值、P50、P95 均为 null。直方图为非累计桶，右闭上界依次为 100、500、1000、2000、5000、10000 毫秒和正无穷。无行可省略直方图。跨层均值使用总毫秒与样本数，不能平均分位数。
- `cost_usd` 是 PostgreSQL 十进制字符串。按迁移 250 的账号计价公式 `SUM(COALESCE(account_stats_cost,total_cost) * COALESCE(account_rate_multiplier,1))` 累计，保留零倍率和零定价。用户费用、兑换和上游共享额度不参与。入账速度试算取窗口小计乘以 60 再除以分钟数。
- `complete` 表示本次完整查到留存行且账号创建时间不晚于窗口起点。无行、账号新建不足整窗时为 false，零仅表示可见小计。消费速度在覆盖不足时标未知。完整查询仍可能遭遇历史清理、采集丢失和迟到入账，不证明入口覆盖、实际交付、已结清或无需求。`latest_minute` 为最近入账归属分钟，空窗省略。对相同账号、权限和 `as_of` 重读，按可见窗口内容的 `revision` 识别修订，替换旧统计。该字段与凭据、策略及冷却版本无关。
- `strata` 按请求组、请求模型、实发模型、上游自报模型、协议、流式与否和计时模式分层。只保留公开 OpenAI 模型目录内的精确 ID，历史请求或实发字段为空时按已有记账语义回退到 `model`，其他值统一为 `unknown`。模型层不代表唯一成功终态。协议取 `responses_http`、`chat_completions`、`messages`、`ws_v2`、`live` 或 `unknown`。历史未逐行记录计时模式，统一为 `unknown`。组为空用 null。账号总账跨组，权限外的组分层省略，`strata_complete=false` 时不能由分层还原总计。
- `runtime` 在存在可核验的冷却、过载或事件时提供，含实际快照时间 `observed_at` 和适用的 `rate_limited_at`、`rate_limit_reset_at`、`overload_until`。时间均为 RFC 3339。历史 `as_of` 不回放冷却状态。缺少期限不保证运行健康。冷却不能证明额度耗尽、429 次数或归因。
- 事件采集已开启且迁移 257 就绪时，额外具备 `accounts.read`、`accounts.identity.read`、`openai.quota.read` 的 OpenAI OAuth 账号可在 `runtime` 看到截至 `as_of` 前 24 小时最近一次 `last_quota_event_at` 和 `last_astra_to_luna_at`。仅取进程内最近尝试见证和账号更新时间均匹配的同次转发事件。降级还须请求、映射、实发均为 Astra，成功终态唯一确认 Luna。未命中、重启、账号变化或证据不足均省略。时间只提示复核，不证明仍在受限或持有当前代凭据。
- 示例属于主动映射。用量缺少唯一成功终态、冲突排除及凭据代证明，普通映射、声明缺失和 mismatch 均不判为降级。完整事件核对走独立的 `POST /api/v1/admin/accounts/pool-events/batch`，按该接口的权限、时效和代次复核。统计查询不读取凭据，也不替代授权观测。禁止据此自动降权、恢复或删除。

### 预算与故障

每进程最多两批在查，服务截止时间 5 秒，数据库单条语句 4 秒。按账号与时间索引限定 24 小时数据，最多 100000 条用量行和 4096 条聚合结果，超限探测各多读一条。单号超过 1024 个关联组无法完整校验，按不可见处理。响应最大 1 MiB。失败不返回部分统计。

| HTTP | 处理 |
| --- | --- |
| 400 | 检查请求大小、格式、数量、正整数与时刻 |
| 401 / 403 | 核对管理面身份及统计权限 |
| 404 | 复核映射和逐号授权 |
| 422 | 超过行数或响应预算，可在调用总预算内缩小批次。单号仍超限标未知 |
| 503 | 服务繁忙、超时或查询失败，退避重试，不能补零 |

回退先停止调用再回退管理 API，保留原累计口径及权限。无需改动记账、调度或运行配置。

### 本地回归

从 backend 运行。可选 PostgreSQL 校验使用隔离的本机 Unix 套接字及单连接临时表，未设置变量时仅跳过 PostgreSQL 用例。勿连接业务库。

```sh
GOMAXPROCS=3 go test -tags=unit ./internal/server/routes ./internal/service -run '^TestPoolMetrics' -count=1
POOL_METRICS_TEST_SOCKET=/absolute/path/to/isolated/socket GOMAXPROCS=3 go test -race -tags=unit ./internal/server/routes ./internal/service -run '^TestPoolMetrics' -count=1
```

## Codex号池事件、受限恢复与策略

2026-12-19 本地候选，未部署。与 chu-aibj、dan-mono 同名分支 `codex/pool-operations-1219` 配套。业务口径见 [AIBJ 最终调度规则](https://github.com/elemasu17/chu-aibj/blob/codex/pool-operations-1219/docs/codex-scheduling-final.md)及[分阶段切换](https://github.com/elemasu17/chu-aibj/blob/codex/pool-operations-1219/docs/codex-scheduling/rollout.md)，调用方见 [GW 运行手册](https://github.com/elemasu17/dan-mono/blob/codex/pool-operations-1219/apps/gw/docs/openai-accounts/pool-operations.md)。GW 沿用受管的受限访问主体，独立 Worker 不访问中转管理面。没有自动授予任何新权限。

### 事件窗口

- 部署时先执行本仓 [256](../backend/migrations/256_codex_pool_policy.sql)、[257](../backend/migrations/257_pool_events.sql)、[258](../backend/migrations/258_codex_auth_recovery.sql)。仅当 `SUB2API_CODEX_POOL_EVENTS_ENABLED=true` 时开启采集。`POST /api/v1/admin/accounts/pool-events/batch` 接收 `account_ids` 数组。受限主体需要 `accounts.stats.read`，逐条历史组也须授权。明细、代次与见证还须 `accounts.read`、`accounts.identity.read`、`openai.quota.read`。只读聚合权限不能获得事件明细。
- 按尝试开始时间在 `[as_of - 10min, as_of)` 内逐账号去重入口。`as_of` 约比当前时钟早 120 秒，等待未决尝试结束。跨账号重试的分母不能跨账号直接相加。返回 `complete`、`gap`、`rate_window`、`delivery` 和受限事件。24 小时历史使用有界环形表及最新样本，`history_complete=false`，水位不能充当无损游标。单批超 5 万次尝试或响应超 1 MiB 时返回 422。事件与统计共享并发预算。
- 默认不能用窗口证明恢复。仅当确认此进程独占原生 Codex HTTP 相关流量及事件读写，无滚动重叠，才可声明 `SUB2API_CODEX_POOL_EVENTS_EXCLUSIVE_SCOPE=openai_http_native_v1`。范围在采集初始化时冻结。WS、图片、Compact、插件及跨族委派不提供完整性证明。重启或切代后先重新绑定和预热。掉数、未决、未知、计数不一致或混用其他范围均不得自动调权。终态以网关实际消费的帧为边界，不主动延长请求等待后续帧。
- 自然请求的模型证据由 [采集器](../backend/internal/service/openai_pool_capture.go)和[族识别](../backend/internal/service/codex_pool_models.go)核验。请求和实际发送均属 Astra，成功终态唯一声明 Luna 且映射无冲突才是强事件。配置映射、复合意图、缺终态和模型冲突不据此惩罚账号。

### 策略、删除和恢复

下表路径统一相对于 `/api/v1/admin/accounts`。所有条件变更必须回读，过期、冲突或结果未知保留原目标对账。禁止在失败后改用普通清错或旧 DELETE。

| 操作 | 受限调用条件与响应 |
| --- | --- |
| `GET /:id/pool-policy` | 实际组完整 `accounts.read`，另需 `accounts.pool-policy`、`accounts.identity.read`、`openai.quota.read`。读取版本、代次、是否拒绝 Astra、分组优先级和提示。最新强证据另需统计权 |
| `PUT /:id/pool-policy` | 同一主体具备统计和状态权限。一次一项动作，`expected_revision`、`expected_credential_generation`、`team5x_confirmed`。只允许明确的 Team 5X OAuth 主体，排除影子及带子号的映射。存在独立冲突时 409，受限隐藏 404 |
| `deny_astra`、`allow_astra` | 关调度后再读版本，需 `accounts.models.write`。解除另需 `accounts.pool-review`、`operator_reviewed` 与唯一 `review_id`。中转对可用能力与发送进行限制，换证、模型同步和关开关不清除存量限制 |
| `demote`、`restore` | 关调度。原组及目标组均核对完整读取、`accounts.groups`、`accounts.schedule`、状态、`accounts.credentials`、模型、删除、恢复、用量及统计。降权只留 5 组并在原数值上加 10。恢复时 GW 提交现行合法组。高级调度开启不新增降权 |
| `hint`、`withdraw_hint` | 需调度权限。提示只在有效时间内用于传统调度同档比较。`SUB2API_CODEX_POOL_KICK_MODE` 为 `off`、`shadow`、`experiment`，缺省关闭。服务回验失败保持原顺序 |
| `POST /:id/delete-codex-if-closed` | 沿用 `accounts.delete`。受限详情在符合条件时返回 `codex_delete_precondition`。行锁内核对目标、代次、修订、停调、影子关系与权限，提交后回执。重复 404、权限隐藏和超时均不证明已删除 |
| `POST /:id/recover-codex-auth-error` | 独立 `accounts.codex-auth-recovery` 与每个实际组的账号读取、身份、凭据、状态和额度权限。核对原始官方请求的永久 401、同主体受管 WHAM 失败、换代、有效新观测、身份与工作区、组集、版本及独立冷却。历史无来源错误不补证。受管记录才可在一次事务恢复状态和调度 |

`SUB2API_CODEX_POOL_POLICY_ENABLED=true` 才接收新增的 Astra 限制。必须在全部承载进程统一开启后再允许 GW 写入。关闭且确知无存量时跳过额外查询。开关启用、存在历史限制或存量不确定时，发送前限时核实，存储异常拒绝受影响请求。回退时先冻结 GW 的新增策略与排序提示，保持历史拒绝和待对账。不得混跑会忽略新限制的旧进程。

离线集成可在 `backend` 用具备私有 Unix socket 及临时 PostgreSQL 的非 root 环境运行 `go test -mod=readonly -tags=poolpg ./internal/repository -run '^Test(PoolOperations|CodexAuthRecovery|CodexConditionalDelete)Postgres$' -count=1`。禁止用共享生产实例运行。
