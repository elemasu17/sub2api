# aibj 原生发布规范

本规范适用于 `elemasu17/sub2api` 的 `aibj` 分支和 `z.aibj.cc` 的原生 systemd 部署。`origin` 指向定制 fork，`upstream` 指向 `Wei-Shaw/sub2api`。构建、备份和部署使用本目录脚本。

## 0. 服务器登记

| 用途 | SSH 入口 | 发布根目录 | 服务与流量 | 约束 |
| --- | --- | --- | --- | --- |
| 生产 relay | `ubuntu@43.130.141.122:12322`，私钥位置由工作站 SSH 配置提供，当前约定为 `~/.ssh/dep-key` | `/opt/sub2api` | `sub2api.service`，回环 `127.0.0.1:8080`，公网 `z.aibj.cc` | 生产发布必须有当次授权。先做资源核验，再执行发布、健康验收和失败回退。 |
| 旧环境测试机 | `47.252.20.150:12322` | `/opt/sub2api` | 已停用 | 禁止作为生产目标。需要恢复演练时，使用隔离实例和独立数据库、Redis。 |

生产与测试机使用不同 SSH 用户。私钥不进入仓库、文档示例或部署参数，文档只登记工作站私有配置定位。服务器地址、端口、用户或用途变化时，必须同步更新本表和 chu-aibj 的[集成总账](../../../docs/deployment-inventory.md)。

## 0.1 低风险双机滚动发布

旧测试机停用后，满足以下条件的低风险上游更新可以按双机滚动方式发布。两个节点使用同一主数据库时，第一台完成数据库迁移并验收后，第二台必须先确认复制或主库可读状态，再切换程序。

- 变更仅包含可向后兼容的新增结构。新增列必须允许空值或有安全默认值，不能删除、重命名或改变既有列语义。
- 发布包来自最终合入提交，迁移指纹变化被部署脚本精确识别。
- 第一台的本机健康、公开设置版本、迁移前后签名、备份和启动日志全部通过。
- 第二台部署前保持旧服务运行，确认它的当前目录、旧 manifest、数据库读取状态和 Redis 角色。
- 两台都使用独立部署锁和各自的加密备份。回退代码时，旧程序必须能够读取迁移后的数据库。

部署脚本只允许 `ADDITIVE_TRANSITIONS` 中登记过的迁移走这条路径，目前有六项：

| 名称 | 迁移 | 批准文件 |
| --- | --- | --- |
| `image_price_8k` | `253_group_image_price_8k.sql`，可空列 | `/opt/sub2api/ops/image-8k-approval.json` |
| `kiro_usage_meters` | `259_kiro_usage_meters.sql`，独立新表和两个索引，不改既有表 | `/opt/sub2api/ops/kiro-meters-approval.json` |
| `codex_claude_group` | `260_codex_device_claude_group.sql`，把两张短期配对表的 `group_id` 检查从 9、11、12 放宽到再加 18，不改列，旧程序写入的行仍满足约束 | `/opt/sub2api/ops/claude-group-approval.json` |
| `image_usage_254` | `254_allow_8k_image_usage.sql`，以 `NOT VALID` 方式放宽图片计费检查，保留既有豁免且旧程序可读 | `/opt/sub2api/ops/image-usage-254-approval.json` |
| `ops_alert_silences` | `255_recreate_ops_alert_silences.sql`，幂等重建历史回滚误删的独立告警静默表和查询索引，不改既有表列 | `/opt/sub2api/ops/ops-alert-silences-approval.json` |
| `promotion_registrations` | `261_promotion_registrations.sql`，仅新增线下推广回执表和索引，旧程序不访问。逐台核验隔离演练和回退证据后方可使用 | `/opt/sub2api/ops/promotion-registrations-approval.json` |

每项绑定上一版和目标版的迁移指纹，以及迁移前后的数据库签名，只允许按登记方向发布。服务器上的批准文件须为 root 所有、权限 0600，内容为 `{"sha256": 归档摘要, "before": 迁移前签名, "previous_commit": 上一版 commit}`。新版启动失败、迁移后签名与登记值一致时，脚本自动回到上一版；签名不在登记值内时停止新版，留待人工处理。显式 `rollback` 同样只接受登记的签名。其他迁移仍需隔离恢复演练。

## 0.2 发布前测试和双机验收门禁

旧环境测试机已停用。低风险上游版本更新可以按双机滚动规则发布，测试包必须来自待生产的同一干净源码提交和同一构建流程，不能用只改 manifest 版本的重打包代替构建。

测试验收至少包括以下内容：

1. 服务能够启动，`sub2api --version` 与 manifest 的版本和 commit 完全一致。
2. 回环健康、就绪、公开设置版本和本次改动涉及的功能通过。生产发布还要检查 `z.aibj.cc` 公网 HTTPS 健康入口。
3. 故意注入启动或健康失败，确认 `current` 自动回到旧版本、旧服务恢复 active、健康检查通过，记录为 `rolled_back`。
4. 记录候选源码提交、构建包 SHA256、两台服务器的版本、验收结果和回退结果，并回填 chu-aibj 的[集成总账](../../../docs/deployment-inventory.md)。
5. 先完成 `sub-01` 的本机和公网验收，再执行 `sub-02`。第二台部署前确认第一台已完成迁移、复制或主库可读状态正常、第二台旧服务仍 active，且第二台的备份能力和部署脚本已就绪。

如果某项修改超出已登记的低风险迁移范围，不能直接套用双机滚动流程。应在隔离实例和独立数据库、Redis 中完成迁移和回退演练，并把外连阻断、账号自动刷新关闭、健康门禁和回退证据写入发布记录。

没有同一源码构建、测试验收和回退证据的版本不得发布生产。

## 1. 确定发布源码

先核对 `git status --short --branch`、`origin/aibj` 和服务器的 `/opt/sub2api/current`、`/opt/sub2api/last-deployment.json`。从最新 `origin/aibj` 开始，确认候选提交包含当前线上提交。工作区有无关改动时，在独立工作树准备候选，保留原工作区的修改、暂存状态和未跟踪文件。

| 发布类型 | 源码准备 |
| --- | --- |
| 上游新版本 | 从 `upstream` 获取指定的正式发布标签 `vX.Y.Z`，核对 GitHub 发布说明和标签提交，从 `origin/aibj` 合入该标签。可复用 `upstream-stable-sync.yml` 创建的同步草稿 PR。处理冲突后检查定制改动和数据库迁移。 |
| 本地定制 | 从 `origin/aibj` 创建功能分支，将本次要发布的代码和相关测试提交，经评审合入 `aibj`。准备构建时，核对合并后的实际提交和发布范围。 |

核对账号导入、分组和调度行为、受限管理权限、兑换购买入口以及禁止官方二进制替换的保护。发现候选缺少已上线改动或混入无关修改时，先修正候选。未提交文件仅在明确属于本次发布且已完成评审和提交后方可纳入。

## 2. 验证并构建

1. 在发布候选提交上运行 `native-checks.yml` 覆盖的原生构建和定制功能检查，并按改动补充前后端回归。GitHub Actions 不可用时，使用相同工具链在本机或独立执行机完成对应检查，记录实际结果。
2. 对比线上提交与候选提交的 `backend/migrations/`，检查新增、重名或内容变更的迁移。涉及迁移时，按运维文档在隔离恢复库验证启动、迁移和受影响功能，记录旧程序与迁移后数据库的兼容性。隔离实例须阻断外连并关闭账号自动刷新。 [恢复演练](OPERATIONS.md#恢复演练)
3. 确认 `aibj` 上的最终提交通过检查并已同步到 fork。从该提交的干净工作树构建。版本为 `X.Y.Z-aibj.N`，其中 `X.Y.Z` 取候选已合入的官方发布标签，本地定制沿用当前上游版本。`N` 延续已发定制版的序号，跨上游版本继续递增。分配前核对线上记录、服务器发布目录和已发标签，避免重用。
4. 使用 [build.sh](build.sh) 显式传入 `VERSION`，核对 `TARGET_ARCH` 与服务器架构一致。构建清单还记录 `migration_fingerprint`，它由嵌入的迁移文件名和内容计算。通过 GitHub Actions 生成正式构建包时，`native-release.yml` 使用 `native-vX.Y.Z-aibj.N` 标签，其产物发布与服务器部署是两个步骤。 [构建与 CI](BUILD.md)
5. 校验产物 SHA256，确认 `manifest.json` 中 `version`、`commit`、`os`、`arch` 与计划一致，且 `build_type` 为 `source`、`dirty_source` 为 `false`，`migration_fingerprint` 为有效 SHA256。记录版本、提交、测试结论和归档 SHA256。

## 3. 部署与验收

1. 通过已配置的 SSH 通道上传归档，在服务器核对工作站或 CI 记录的 SHA256。确认 systemd 服务、当前版本及其发布目录、备份配置和可用磁盘空间。使用服务器上已核对的发布脚本 `/opt/sub2api/ops/deploy.py`。

   ```sh
   sudo python3 /opt/sub2api/ops/deploy.py "$archive" \
     --sha256 "$expected_sha256" --database sub2api \
     --public-health-url https://z.aibj.cc/api/v1/settings/public
   ```

   双机滚动发布时，公网域名可能把探测请求分到另一台旧版本节点，导致第一台的公网版本检查失败并自动回退。两台都要加 `--public-health-origin <本机公网 IP>`，sub-01 为 `43.130.141.122`，sub-02 为 `43.166.241.177`。公网探测会直连本机入口，仍以 URL 中的域名做 SNI 和证书校验。

   `archive` 为服务器上归档的绝对路径，`expected_sha256` 为可信构建端记录的摘要。脚本校验包、候选二进制版本和当前旧版本身份后，在旧版本仍服务时生成加密备份。只有恢复条件满足后才停止应用，切换 `current`，启动服务并检查回环和公网 HTTPS 版本接口。公网探测使用固定的 `User-Agent: sub2api-deploy-health/1`，避免边缘防护把健康探测误判为无效客户端。已经正确解包的同摘要 staged release 会复用。测试机可以省略公网参数，只检查隔离回环地址。 [部署脚本](deploy.py)
2. 核对 `/opt/sub2api/last-deployment.json` 的 `phase` 为 `completed`，版本、提交和目标目录与计划一致，且 `backup` 指向有效的加密备份。记录还应包含 `attempt`、`failed_phase`、`auto_rollback`、`rollback_reason`、健康版本和备份信息。涉及迁移时，确认预期迁移在 `schema_migrations` 中。检查 `systemctl is-active sub2api.service`、公开接口 `/api/v1/settings/public` 的版本、启动日志及本次改动涉及的功能。
3. 新程序启动或健康检查失败时，脚本先停止失败版本，再核对发布记录所有权和 `current` 仍指向本次 `target_release`，原子切回经过验证的旧版本，启动旧服务并再次健康检查。能够停服的发布在停服前必须确认旧版本存在、候选二进制和 manifest 身份一致、前后版本具有相同且有效的 `migration_fingerprint`，并且部署前数据库迁移签名可读取。迁移指纹变化或缺失的发布在停服前拒绝执行，避免进入无法安全回滚的维护窗口。回滚时数据库迁移签名变化或暂时不可读会写入记录，但不会阻止相同迁移指纹的旧版本恢复。只有旧版本无法验证、旧版本启动失败或健康检查失败时才进入人工恢复状态，脚本不会为了记录失败而再次主动停止服务。
4. 可以显式回滚到最近一次记录的 `previous_release`。

   ```sh
   sudo python3 /opt/sub2api/ops/deploy.py rollback --database sub2api
   ```

   回滚前脚本校验 `current`、`target_release`、`previous_release`、迁移签名、迁移指纹和服务状态。命令不接受任意目标路径。原子切换后会启动旧版本并进行健康验收，失败时记录当前服务状态和错误原因，不再为了记录回滚失败而主动停服。 [运维与恢复](OPERATIONS.md)

## 4. 清理服务器历史版本

每次上线验收通过后执行。竞争部署锁前先准备好命令，拿到锁后重新读取记录。以下命令在服务器运行，锁被占用时退出并在正在进行的部署结束后重新核对。

```sh
sudo flock -n /run/lock/sub2api-deploy.lock bash
```

在持锁的 shell 内查看部署状态和待整理目录。

```sh
systemctl is-active sub2api.service
readlink -f /opt/sub2api/current
cat /opt/sub2api/last-deployment.json
find /opt/sub2api/releases -mindepth 1 -maxdepth 1 -type d -print
```

1. 确认 `phase=completed` 且 `current` 解析到 `target_release`。确认 `previous_release` 指向 `/opt/sub2api/releases/` 下另一个真实存在的直属版本目录，并核对本次加密备份的 SHA256。上一个版本以这次部署前实际运行的版本为准，版本号和目录排序仅供参考。关键记录、目录或备份无法核实时暂停清理。
2. 列出保留的两个目录和待删除的历史发布目录。逐项确认后，仅对明确列出的旧版本目录执行 `rm -r --`，传入各目录的完整路径。清理范围限于 `/opt/sub2api/releases/` 的直属历史发布目录。发现 `.release-*`、符号链接或用途不明的目录时先查明归属。独立备份、恢复记录、配置和运行数据继续按各自的保留策略管理。
3. 复查发布目录只保留当前版和上一个历史版，重新核对服务和公开版本接口，退出持锁 shell。发布记录中写明保留版本、已删除目录和备份路径。发现未清理的目录时注明原因。
