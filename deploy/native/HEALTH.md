# Sub2API 本机健康守护

这个守护只在 relay 主机本机运行。它与 Node 探针和业务账号操作无关，也不会回滚发布、修改数据库、读写账号、刷新令牌或输出凭据。默认是观测模式。只有管理员显式 `arm` 后，它才可能执行唯一动作 `systemctl restart sub2api.service`。

## 部署前需要核验的线上参数

请由 relay 维护人核验以下值后再写入 `/etc/sub2api/health-guard.json`。文件建议为 `root:root`、`0600`。密码只在 `redis_password_file` 指向的现有 root-only 文件中读取，不把密码写入本配置、命令行、状态或审计。

| 参数 | 默认值 | 需要现场核验 |
| --- | --- | --- |
| `root` | `/opt/sub2api` | 当前发布根目录 |
| `database` | `sub2api` | PostgreSQL 数据库名 |
| `redis_host` / `redis_port` | `127.0.0.1` / `6379` | Redis 本机监听地址 |
| `redis_cli` | `/usr/bin/redis-cli` | CLI 绝对路径 |
| `redis_password_file` | 空 | 仅当 Redis 要求密码时填写私有文件路径 |
| `probes` | `/health`、`/setup/status`、`/api/v1/settings/public` | 必须各有一个 `liveness`、`readiness`、`version`，路径固定且只允许回环地址 |
| `maintenance_path` | `/run/sub2api/maintenance.json` | 根控或发布端实际维护标记路径和 JSON 格式 |
| `state_dir` | `/var/lib/sub2api/health-guard` | 守护状态和审计目录 |
| `cooldown_seconds` | `1800` | 跨重启冷却时间 |
| `sample_interval_seconds` | `60` | 两次计入失败或恢复样本的最短间隔 |
| `recovery_grace_seconds` | `180` | 重启后的启动宽限期 |
| `service_unit_path` | `/etc/systemd/system/sub2api.service` | 实际服务单元路径 |
| `service_unit_sha256` | 空 | 必须填入现场已核验的服务单元 SHA256。空值只能观测，不能产生重启资格 |

示例配置不含任何凭据。

```json
{
  "root": "/opt/sub2api",
  "database": "sub2api",
  "redis_host": "127.0.0.1",
  "redis_port": 6379,
  "redis_cli": "/usr/bin/redis-cli",
  "redis_password_file": "/etc/sub2api/redis.password",
  "probes": [
    {"name": "liveness", "kind": "liveness", "url": "http://127.0.0.1:8080/health"},
    {"name": "readiness", "kind": "readiness", "url": "http://127.0.0.1:8080/setup/status"},
    {"name": "version", "kind": "version", "url": "http://127.0.0.1:8080/api/v1/settings/public", "version_path": "data.version"}
  ],
  "maintenance_path": "/run/sub2api/maintenance.json",
  "state_dir": "/var/lib/sub2api/health-guard",
  "cooldown_seconds": 1800,
  "sample_interval_seconds": 60,
  "recovery_grace_seconds": 180,
  "service_unit_path": "/etc/systemd/system/sub2api.service",
  "service_unit_sha256": "0000000000000000000000000000000000000000000000000000000000000000"
}
```

还需确认三个响应符合固定业务契约，且 `settings/public` 的 `data.version` 返回当前版本。缺少版本、迁移指纹、服务 PID 身份、资源数据、systemd 服务单元摘要或依赖状态时，守护只观测并保持禁动。

## 安装与启用

以下命令由维护人根据实际安装位置执行。它们不发布程序、不重启 Sub2API，也不执行真实授权任务。

```sh
install -o root -g root -m 0755 health_guard.py /usr/local/sbin/sub2api-health-guard
install -o root -g root -m 0644 sub2api-health-guard.service /etc/systemd/system/sub2api-health-guard.service
install -o root -g root -m 0644 sub2api-health-guard.timer /etc/systemd/system/sub2api-health-guard.timer
install -d -o root -g root -m 0700 /var/lib/sub2api/health-guard
# 先安装并核验 /etc/sub2api/health-guard.json，默认 state 中 armed=false
systemctl daemon-reload
systemctl enable --now sub2api-health-guard.timer
```

启用 timer 只开启观测。安装前应记录 `/etc/systemd/system/sub2api.service` 的 SHA256，并填入配置。缺少摘要时即使执行 `arm` 也不能通过重启门槛。根控定时器、部署脚本和本守护都使用 `/run/lock/sub2api-deploy.lock`。守护拿不到锁会退出本轮，不等待、不抢占部署。

## 裁决条件

每轮先检查维护标记。维护中不采样业务探针，也不做动作。非维护时读取 `current`、最近成功部署记录、release manifest、migration signature、PostgreSQL `SELECT 1`、Redis `PING`、本机内存/负载/磁盘、systemd 状态、服务主进程 `/proc` 身份和服务策略。所有读操作都有大小或超时上限，状态和审计文件为 `0600`。

重启候选必须同时满足以下条件。

1. `arm` 已持久化，且没有手工暂停、异常交接、冷却或未决动作。
2. `sub2api.service` 为 `active/running`，主 PID 存在，`/proc` 的可执行文件和工作目录都解析到当前 release。
3. 当前版本与成功部署记录、公开回环响应的版本一致。迁移指纹与成功部署记录一致。
4. PostgreSQL、Redis、资源阈值和严格 systemd 策略均通过。
5. 所有回环探针都在本轮连接失败或超时，连续三轮保持同一 PID 和进程启动身份。任一探针返回 5xx、429、其他部分失败或未知，都会清零失败轮次并禁动。
6. 冷却时间从上一次已持久化动作开始计算，并跨主机重启保留。采样间隔不足时不增加失败计数。

满足后先持久化动作意图，再执行固定命令 `systemctl restart sub2api.service`。一次动作最多一次尝试。重启后的 `recovery_grace_seconds` 内允许服务完成启动，超过宽限期后仍未通过才进入交接状态。服务必须随后连续两轮通过所有门槛和所有探针，才记录 `recovered`。动作异常或回读失败进入交接状态，不会自动再次重启。

## CLI

所有管理命令也与部署共用锁。`resume` 和 `recover` 都会清除自动动作资格，必须重新 `arm`。`recover` 只清除已由人工核验的交接状态，不代表服务已经健康。

```sh
sub2api-health-guard status --json
sub2api-health-guard audit --count 40 --json
sub2api-health-guard arm --owner ops --note 'reviewed local parameters'
sub2api-health-guard disarm --owner ops --note 'maintenance window'
sub2api-health-guard pause --owner ops --note 'manual stop'
sub2api-health-guard resume --owner ops --note 'maintenance ended, re-arm required'
sub2api-health-guard handover --owner ops --note 'investigate failed recovery'
sub2api-health-guard recover --owner ops --note 'operator verified service and dependencies'
```

控制文件、观测状态和 JSONL 审计均持久保留。审计只记录时间、事件、脱敏理由、动作 ID 和 PID，不记录 URL 响应体、命令输出、环境变量或密码。

## 验证

```sh
python3 -m unittest discover -s tests -p 'test_health_guard.py'
python3 -m py_compile health_guard.py
systemctl status sub2api-health-guard.timer --no-pager
sub2api-health-guard status --json
```

本地单测使用临时目录和模拟采样，不连接生产、不执行 systemd 重启。接入生产前应由维护人核验本文参数、服务单元策略摘要、维护标记格式、数据库/Redis 连接方式和探针版本字段，再决定是否显式 arm。
