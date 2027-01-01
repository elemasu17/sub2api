# 线下推广注册回执

2027-01-01 本地候选，未部署或启用。依赖 chu-aibj 提供方 `acaabaca8f34c2b0fb7d01533f8e39d2fcc2b91c` 的 `docs/contracts.md` 和 `docs/offline-promotion.md`。管理端为 dan-mono 本地候选 `016dcaba9ede0c2b290b2e2713b54856554f615f`。集成记录由 chu-aibj 的 `docs/deployment-inventory.md` 维护。

## 业务边界

只消费 `/register` 专用的 `#promo=` 片段。路由初始化前去掉片段，保留已有邀请等查询参数。注册页挂载且可见后调用限流的同源 `POST /api/v1/promotion/claim`。已有账号被重定向、无片段、失败或凭据无效时沿用原流程。服务端到企业站兑换 180 秒内的一次性凭据，主机限定的签名 HttpOnly Cookie 保留原到访的 30 天截止时间。推广值不参与注册许可、邀请码、优惠码、赠金、支付或调度。

仅公开认证组请求可携带来源。新账号提交时在同一事务写入 [promotion_registrations](../../backend/migrations/261_promotion_registrations.sql)。该表以本地用户编号唯一约束，失败时回到保存点，外层事务回滚同时取消事件。未收到有效来源时不写。缺表或推广表被维护锁住时跳过并记告警，此类漏记不能由心跳补回。

## 原生发布准备

遵守[原生发布规范](RELEASE.md)。本地候选从 `origin/main` 建独立分支后快进到 `0.2.34-aibj.43` 定制基线 `33b862ca113f2704fe67874ed988b499c6294d6a`。该基线包含开工时的 `origin/main` 与 `origin/aibj`。仅评审这条定制基线以上的本单差异，发布前重新对齐最新在服和定制分支。不得直接将上游分支作为在服制品。

1. 迁移 261 仅新增表和未交付记录索引，仅登记 .43 至目标迁移的精确指纹及迁移前后签名，必须具备与正式归档一致的隔离演练证据及逐台批准文件。按规范在独立数据库和 Redis 上完成备份恢复、阻止外联、关闭自动刷新、迁移、健康和旧版本回退演练。临时 PostgreSQL 单测不能替代生产备份演练。
2. 企业站受保护接口可用后，在两个节点的私有 `/etc/sub2api/runtime.env` 配置相同的 `AIBJ_PROMOTION_ORIGIN`（官网 HTTPS 源，无尾斜杠）和 `AIBJ_PROMOTION_RELAY_KEY`（与企业站专用回传密钥一致）。两端使用同一可写主库，密钥同步轮换。缺少配置默认关闭。禁止将回传密钥注入前端、日志和管理端。
3. 后台每 30 秒尝试发送，单轮最长 12 秒、最多 32 条，按 `FOR UPDATE SKIP LOCKED` 领取，90 秒租约，单个 HTTP 请求 2 秒超时。失败后使用原事件 ID 重试。只发送匿名事件 ID、已兑换动作 ID 和建号秒数，另发待回传数。停机时随后台服务停止，未确认行保留。
4. 监控 `promotion capture unavailable`、`promotion delivery unavailable` 和下列汇总。企业站最近心跳超过 180 秒或有待处理记录时注册数不可判为零。回退时先停止新增推广，尽可能排空，再关闭两端推广配置并回到已核对的旧制品，保留表和待送记录。禁止重建事件编号或复制原始账号信息到其他系统。

```sql
SELECT count(*) AS pending, min(registered) AS oldest_registered
FROM promotion_registrations WHERE delivered_at IS NULL;
```

## 本地验证

前端执行 `pnpm typecheck`、`pnpm exec vitest run src/utils/__tests__/promotion.spec.ts src/views/auth/__tests__/RegisterView.spec.ts src/router/__tests__` 和 `pnpm build`。后端执行 `go test -tags unit ./internal/promotion` 并验证注册、路由和生命周期相关用例，使用 `go build -tags embed` 验证合并制品可构建。指定 `AIBJ_PROMOTION_TEST_SOCKET` 指向临时 PostgreSQL 的本地套接字目录才执行数据库用例，约定端口 56324、测试库 promo_test、会话级临时表。测试只使用合成数据。
