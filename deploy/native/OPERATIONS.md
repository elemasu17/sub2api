# 原生发布与本地备份

本目录通过源码构建 Linux 二进制，由 systemd 运行，不发布容器镜像，不依赖对象存储。构建入口和上游同步见同目录构建文档。

`aibj` 的生产发布、验收与历史版本清理统一按 [aibj 原生发布规范](RELEASE.md) 执行。

服务器入口登记和生产、测试边界见 [RELEASE.md 的服务器登记](RELEASE.md#0-服务器登记)。测试机只能用于隔离演练，测试结果必须回填集成总账，不能替代生产回读。

每次 Sub2API 程序变更都必须先按 [发布前测试门禁](RELEASE.md#01-发布前测试门禁) 在测试机部署和验收。测试结束后停止 `sub2api.service`、PostgreSQL 和 Redis，并回读服务状态。测试机资源有限，不能把测试完成后的服务留在运行状态。

## 目录与权限

- `/opt/sub2api/releases/<version>`：部署用户/root 持有，服务用户只读；程序与 resources 必须成套。
- `/opt/sub2api/current`：当前版本链接；禁止在运行目录执行 git pull。
- `/etc/sub2api/runtime.env`：0600，systemd 读取；保存原有密钥，配置 `DATA_DIR=/var/lib/sub2api`、`PRICING_DATA_DIR=/var/lib/sub2api` 和明确的数据库/Redis 地址。
- `/var/lib/sub2api`、`/var/log/sub2api`：服务用户可写；保留 config.yaml、.installed、pages、插件数据。
- `REDEEM_PURCHASE_URL`：空值不显示购买入口；填入 HTTPS 地址后重启服务生效，普通新标签链接不附带登录令牌。
- `ALLOW_OFFICIAL_BINARY_UPDATES=false`：固定在原生 service 中；官方网页下载升级和回滚不能替换定制程序。

数据库和 Redis 必须只监听本机/受保护网络。迁移期间不要同时升级大版本。应用连接角色、JWT/TOTP 密钥及原有环境配置必须保留。

## 备份

将 `backup.py` 安装为 `/usr/local/sbin/sub2api-backup`（root，0700），公钥放 `/etc/sub2api/backup/recipient.asc`，配置 `/etc/sub2api/backup/config.json`（0600）。**解密私钥只在独立恢复设备保存，勿提交 Git 或复制到生产备份目录。**

配置例（数据库名及路径按实际部署调整）：

```json
{
  "mode": "native",
  "database": "sub2api",
  "backup_dir": "/var/backups/sub2api",
  "recipient_file": "/etc/sub2api/backup/recipient.asc",
  "release_dir": "/opt/sub2api/current",
  "paths": {
    "data": "/var/lib/sub2api",
    "service-config": "/etc/sub2api",
    "nginx": "/etc/nginx",
    "certificates": "/etc/letsencrypt"
  }
}
```

若 Redis 使用密码，另设 `redis_password_file` 指向 root-only 文件。脚本不把密码写进命令行或输出。应用数据库采用 PostgreSQL 18 客户端通过本机 postgres 身份导出，不依赖 shell 加载 .env。

```sh
sudo /usr/local/sbin/sub2api-backup --label manual
sudo /usr/local/sbin/sub2api-backup --quiesce --label before-upgrade
```

日常备份不中断服务，PostgreSQL 和 Redis 各自生成一致快照，二者不是同一事务时间点。升级前使用 `--quiesce` 排空并停止应用，保存同一维护窗口的状态后自动恢复应用；发布脚本已经停应用时，备份不会自行启动它。Redis 保存独立 RDB，不在线复制变化中的 AOF。

归档包括数据库逻辑 dump、集群角色、Redis RDB、运行中的真实程序及资源、配置、持久密钥和数据；容器迁移模式也会保存容器可写层中的实际二进制。文件先在0700临时目录生成，完成 GPG 公钥加密后清理明文；输出密文 SHA256。失败不产生看似成功的归档，已停止的应用会在 finally 中恢复。

安装 timer 后每日北京时间04:15左右生成一份本地备份。timer 只装在主库节点（当前为 sub-01），副本节点不装：副本上长时间 `pg_dump` 会被复制冲突取消，数据已经通过流复制同步到副本。备份成功后执行 `--keep 7`，只保留最近 7 份本工具生成的归档（每日和发布前备份一起计数），连同对应的 `.sha256` 一起删除。不匹配归档命名的文件、符号链接和 `.partial` 文件不会被删除。手动运行时不带 `--keep` 则不清理。

`pull-backups.py` 通过 SSH/rsync 拉取密文并验证校验值。Mac 未开机时不能承担唯一异机定时备份目标；可以把同一工具放在常开的 SSH 主机/NAS 执行。脚本不使用 `--delete`。

## 恢复演练

在保存私钥的设备运行 GPG 解密到0700临时目录，再运行 `verify-backup.py`。它验证每个文件和恢复组件，拒绝路径穿越、符号链接、额外文件和校验失败。

`restore.py` 在服务器将已解密的备份恢复到**全新的数据库和目录**，拒绝覆盖已存在的目标。它不会启动服务或切换生产。原应用角色须先存在。

```sh
sudo python3 restore.py /protected/recovery.tar.gz \
  --database sub2api_restore_check --owner sub2api \
  --directory /var/lib/sub2api-restore-check
```

恢复验证还需：检查数据库记录数量和迁移清单；隔离 Redis 加载归档中的 RDB；修正复制配置中的连接地址；用归档配套程序在仅本机端口启动。演练实例必须阻断外连并关闭自动刷新，避免复制出的生产 refresh token 被再次消费。测试后清理明文临时归档。

实际恢复 Redis 时，应用必须停止；目标目录不能残留旧 AOF，否则它会优先于 RDB加载。先使用独立RDB启动、确认加载，再启用AOF并等待重写完成；不得混用不同备份的PostgreSQL/Redis。完整恢复保留归档中的密钥，不能重新生成TOTP/JWT密钥代替。

## 后续发布

将支持 Codex 分组选择的版本退回仅支持组 9 的 `0.2.27-aibj.20` 时，先设置 `CODEX_DEVICE_ENABLED=false` 并重启生效。保持设备配对关闭，直到数据库中所有 `acknowledged=false AND expires_at>now()` 的会话均已过期（设备会话原始有效期为 15 分钟），再在旧版开启。这样原先选择组 11 或 12 的未完成会话不会被旧程序按组 9 处理。尚未 ACK 的临时 Key 随会话到期，下一次 start 按批清理。已 ACK 的 Key 保留原有分组。保留新增的会话列及生产备份。

`deploy.py` 要求干净源码构建的包与独立提供的 SHA256，验证架构、版本、候选二进制身份和逐文件清单。它会将归档解包到按 SHA256 命名的持久 staged release。再次使用同一摘要时先验证并复用该目录，避免重复解包。备份在旧版本仍服务时完成，恢复条件满足后才停止应用、切换 `current`、启动并检查公开版本接口。

```sh
sudo python3 deploy.py /protected/sub2api_VERSION_linux_amd64.tar.gz \
  --sha256 VERIFIED_SHA256 --database sub2api \
  --public-health-url https://z.aibj.cc/api/v1/settings/public
```

备份成功后、切换程序前，脚本将版本、源码 commit、旧/新程序目录、备份位置、备份 SHA256、版本迁移指纹和数据库迁移指纹原子写入并持久化到 `/opt/sub2api/last-deployment.json`。记录包含递增的 `attempt`、`failed_phase`、`auto_rollback`、`rollback_reason`、健康版本和备份信息，并在每个关键阶段继续原子更新。记录只保存备份路径、校验和等定位信息，不保存密钥或命令输出。部署脚本会实际读取备份旁车 `.sha256`，再分块重算备份文件，摘要不一致即视为备份失败。

备份失败时，脚本保留 staged release，旧服务仍保持运行，失败结果写入记录。候选二进制版本和旧版本身份会在停服前校验。迁移指纹变化或缺失、没有可验证旧版本或部署前迁移签名不可读时，脚本在停服前拒绝发布。暂存目录移动、`current` 原子切换或记录落盘失败时会先尝试恢复原服务。新程序启动或健康检查失败时，脚本停止失败版本，核对记录和 `current` 的所有权，自动切回旧程序，启动旧程序并重新健康检查。相同迁移指纹表示两个程序使用同一组迁移文件，数据库签名变化或暂时不可读会作为恢复证据写入记录，但不会阻止旧版本恢复。旧程序无法验证、启动失败或健康检查失败时进入人工恢复状态，脚本不会为了记录失败而再次主动停止服务。

显式回滚只使用 `last-deployment.json` 的 `previous_release`。

```sh
sudo python3 deploy.py rollback --database sub2api
```

脚本在执行前核对 `current` 是否指向记录的 `target_release`，核对目标和旧版本均为 releases 的直属真实目录，复核迁移签名与当前数据库一致，并要求服务处于 active。通过后停止服务，原子切换到 `previous_release`，启动并健康验收。任一步失败都会把 `phase`、`failed_phase`、`service_stop_state`、当前链接和 `rollback_reason` 原子写入记录，不会为了记录失败而再次主动停服。命令没有任意路径或 shell 参数。所有 deploy 和 rollback 命令共用 `/run/lock/sub2api-deploy.lock`，拿不到锁立即退出。

此脚本针对已完成原生安装的后续发布；首次容器迁移应先完成隔离恢复演练，停旧应用后再做最终dump和Redis快照，保留旧目录与容器直到验收完成。切换后只禁用旧sub2api相关容器的重启策略，不停止同机其他业务。
