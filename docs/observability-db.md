# gin-demo 的可观测性与数据库接入（2026-12-19 更新）

这篇说明 `gin-demo` 的三类可观测能力：**日志**（stdout 单行 JSON，Alloy 采集；OTLP 直推为可选项默认关）、**指标**（ServiceMonitor 拉 + OTLP 推双路）、**数据库**（MySQL）。代码在 `main.go`，配置在 `deploy/charts/gin-demo/files/app-config.yaml`。

## 1. 三种信号分别发到哪里

| 信号 | 方式 | 目标 | 客户端库 / 环境变量 |
| --- | --- | --- | --- |
| Traces | OTLP/HTTP push | Tempo 2.9 `tempo.observability.svc:4318`（2026-12-20 由 Jaeger 改） | `otlptracehttp`；`observability.otlpEndpoint`（env `OTEL_EXPORTER_OTLP_ENDPOINT` 可覆盖） |
| Logs ①（主） | stdout JSON 单行 → Grafana Alloy 采 | Loki（`{namespace="forge-dev"}`, `app="gin-demo"`） | `slog.NewJSONHandler(os.Stdout)`；字段 time/level/msg/service/version + 业务字段，请求日志带 trace_id/span_id/method/route/status/duration_ms |
| Logs ② | OTLP/HTTP push | Loki 原生入口 `loki.observability.svc:3100/otlp/v1/logs` | `otlploghttp`；`OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` |
| Metrics ① | pull `/metrics` | Prometheus（ServiceMonitor，`job="gin-demo"`） | `promhttp` + `gin_demo_http_requests_total`、`gin_demo_http_request_duration_seconds` |
| Metrics ② | OTLP/HTTP push | Prometheus OTLP 接收器 `...observability.svc:9090/api/v1/otlp/v1/metrics` | `otlpmetrichttp`；`OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` |
| DB | SQL | MySQL（WSL Docker，`host.docker.internal:3306`，库 `gin_demo`，表 `visits`） | `go-sql-driver/mysql`；`DATABASE_DSN`（Secret `gin-demo-db`） |

> 日志规范（2026-12-20 18:25 起）：**日志只走 stdout**（单行 JSON，Alloy 采集），字段约定见 README；OTLP 日志通道保留代码但默认关闭（`observability.logsEndpoint: ""`），避免 Loki 里同一行日志出现两份。指标仍是双路演示（pull `gin_demo_http_*` + push `gin_demo_otlp_*`）。

## 2. 代码层面做了什么（main.go）

- **`setupTelemetry`**：按 env 分别创建 tracer / logger / meter provider。`OTEL_EXPORTER_OTLP_ENDPOINT` 为空时不启用任何信号（本地直接 `go run .` 不报错）；`OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` / `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` 各自独立，配了就启用对应 exporter。
  - 日志用 `sdklog.NewLoggerProvider(WithResource, WithProcessor(NewBatchProcessor(otlploghttp)))`，`otel.SetLoggerProvider`。
  - 指标用 `sdkmetric.NewPeriodicReader(otlpmetrichttp, WithInterval(OTEL_METRIC_EXPORT_INTERVAL 或 10s))` + `sdkmetric.NewMeterProvider(WithReader)`，`otel.SetMeterProvider`。
- **`tracingMiddleware`**：每个请求建一个 server span（`GET /route`），结束后：
  - Prometheus 计数器/直方图 `Inc/Observe`；
  - OTLP 计数器 `gin_demo_otlp_requests_total{method,route,status}` + 直方图 `gin_demo_otlp_request_duration_seconds{method,route}`；
  - `slog.Info("http_request", ... trace_id ...)` 一行 JSON 到 stdout（Alloy → Loki）；
  - `tel.emitLog(ctx, ...)` 推一条结构化日志（带 method/route/status/trace_id/span_id）到 OTLP。
- **`setupDB` / `dbMiddleware`**：`sql.Open("mysql", DSN)`，启动时 ping 一次（失败只打日志不退出），`/healthz` 每次 ping 返回 `db: ok|error|disabled`。
  - `POST /visits/:name?note=xxx` → `INSERT INTO visits(name, note)`
  - `GET /visits` → 最近 20 行
- **配置入口**：应用配置在 `deploy/charts/gin-demo/files/app-config.yaml`（`service.name/version`、`database.enabled`、`observability.{otlpEndpoint,logsEndpoint,metricsEndpoint,metricExportInterval}`），chart 用 `templates/configmap.yaml` 打成 ConfigMap 挂到容器 `/etc/gin-demo/app-config.yaml`，应用启动时读取（路径可用 `APP_CONFIG` 覆盖；本地 `go run .` 不带配置文件时回退默认值/env）。部署参数（副本/镜像/资源/Ingress/ServiceMonitor）仍在 `values.yaml`；DSN 走 Secret `gin-demo-db` 的环境变量 `DATABASE_DSN`（`secretKeyRef`，不落 ConfigMap/values）。优先级：默认值 < app-config.yaml < 环境变量（`OTEL_*`、`PORT` 可覆盖）。

## 3. 集群里做了什么（一次性动作）

1. **MySQL**（WSL）：
   ```bash
   # 建库 gin_demo、用户 gin_demo@%（随机口令）、表 visits
   # CREATE TABLE visits(id BIGINT UNSIGNED AUTO_INCREMENT PK, name VARCHAR(64), note VARCHAR(255), created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP, KEY idx_created(created_at))
   ```
   用户口令随机生成，写在 k8s Secret 里，**不要**提交进 Git；创建语句见上面命令行（在 `/root/docker/mysql` 的容器里执行，root 口令读 `/root/docker/mysql/.env`）。
2. **Secret**（ns `forge-dev`）：`kubectl -n forge-dev create secret generic gin-demo-db --from-literal=DATABASE_DSN='gin_demo:<pw>@tcp(host.docker.internal:3306)/gin_demo?charset=utf8mb4&parseTime=true&loc=Local&timeout=5s&readTimeout=5s&writeTimeout=5s'`。**它不由 ArgoCD 管理**（不在 Git），删 Application 不会删它，重装时要重新建或用 `existingSecret`。
   - Pod 里访问 MySQL 走 `host.docker.internal`（CoreDNS 转发到节点 resolv.conf，解析为 `192.168.65.254`）；实测 Pod 内 `nc 192.168.65.254 3306` 通。
3. **Prometheus 开启 OTLP 接收器**（observability）：
   - 改 `/root/k8s/forge/observability/prometheus/values.yaml`：`prometheus.prometheusSpec.enableOTLPReceiver: true` + `otlp.promoteResourceAttributes: [service.name, service.namespace, service.version, k8s.namespace.name, k8s.pod.name]`。
   - `helm upgrade --install prometheus prometheus-community/kube-prometheus-stack --version 92.22.0 -n observability -f values.yaml`，Prometheus Pod 滚动重启一次（StatefulSet 0→1）。
   - 验证：`GET /api/v1/status/flags` 里 `web.enable-otlp-receiver=true`；`POST /api/v1/otlp/v1/metrics` 空 payload 返回 200。
   - 注意：Grafana 内置的 Prometheus 数据源会**自动**看到 push 来的指标（同一个 TSDB），无需改数据源。
4. **Loki OTLP 入口**：无改动。Loki 3.6.11 的 `/otlp/v1/logs` 原生可用（`auth_enabled: false`，实测 POST 返回 204，`service_name` 自动成为 label）。

## 4. 验证清单（都实际跑过，2026-12-19 19:10）

```bash
# ① 经 Ingress 调接口
curl --noproxy '*' --resolve forge-dev.mirai-wsl.net:80:100.117.83.21 http://forge-dev.mirai-wsl.net/gin-demo/healthz          # {"db":"ok",...}
curl --noproxy '*' --resolve forge-dev.mirai-wsl.net:80:100.117.83.21 -X POST 'http://forge-dev.mirai-wsl.net/gin-demo/visits/forge?note=demo'  # {"status":"inserted"}
curl --noproxy '*' --resolve forge-dev.mirai-wsl.net:80:100.117.83.21 http://forge-dev.mirai-wsl.net/gin-demo/visits           # 读回 rows
curl --noproxy '*' --resolve forge-dev.mirai-wsl.net:80:100.117.83.21 http://forge-dev.mirai-wsl.net/gin-demo/hello/forge      # trace_id

# ② Tempo（http://tempo.mirai-wsl.net 或 Grafana Tempo 数据源；9110/3200，trace 过滤 service.name=gin-demo）
curl -s -G 'http://tempo.mirai-wsl.net/api/search' --data-urlencode 'q={resource.service.name="gin-demo"}' → 返回 gin-demo 的 traces
curl -s --resolve tempo.mirai-wsl.net:80:100.117.83.21 'http://tempo.mirai-wsl.net/api/v2/traces/<trace_id>' -H 'Accept: application/json' → 返回 span JSON

# ③ Prometheus（UI: http://prom.mirai-wsl.net）
gin_demo_http_requests_total{namespace="forge-dev"}          # pull 侧，5 条 series（/healthz /metrics /hello/:name...）
gin_demo_http_request_duration_seconds_bucket{namespace="forge-dev"}
gin_demo_otlp_requests_total{job="gin-demo"}                # push 侧，5 条 series，带 service_name/service_version
gin_demo_otlp_request_duration_seconds_bucket{job="gin-demo"}

# ④ Grafana（http://grafana.mirai-wsl.net，admin/forge-admin）→ Explore → Loki
{namespace="forge-dev", app="gin-demo"}   # Alloy 采的 stdout JSON，可 | json 展开 trace_id
{service_name="gin-demo"}         # 应用直推的 OTLP 日志，带 severity_text=INFO
# 然后 Grafana Explore → Jaeger，Trace ID 填上面 trace_id 可串联
```

## 5. 排障点（实测碰到过的）

- **`OTEL_METRIC_EXPORT_INTERVAL` 单位**：OTel 规范里该环境变量是毫秒整数（如 `10000`），不是 `5s`；写 `5s` 会被 SDK 打一条 `parse duration: invalid duration: expected integer milliseconds` 并忽略（不影响其他功能）。我在本地测试时踩到过，chart 里没设这个变量（默认 10s）。
- **Loki OTLP 路由**：入口是 `/otlp/v1/logs`（不是 `/v1/logs`）。OTLP exporter 用 `WithEndpointURL(".../otlp/v1/logs")` 时不会自动追加路径；直接传 base URL（`.../otlp`）也会被 SDK 追加 `/v1/logs`，所以显式写全路径最稳。
- **Prometheus OTLP 路由**：`/api/v1/otlp/v1/metrics`；不开 `--web.enable-otlp-receiver` 会返回 404 + 提示。kube-prometheus-stack 92.22.0 的 `enableOTLPReceiver` 模板已支持，直接 helm upgrade 即可，不用手改 args。
- **`/healthz` 做 readiness**：它现在会 Ping DB（超时走 context 约 5s），DB 挂时 `/healthz` 仍返回 200 但 body 里 `db: error: ...`——readiness 不看 body，所以 Pod 不会因为 DB 掉线被重启，这是有意的（先保证服务活着，能报警查日志）。
- **日志重复（已解决）**：2026-12-20 起默认只走 stdout JSON（OTLP `logsEndpoint` 留空），Loki 里不再有双份；若设了 `logsEndpoint` 会恢复双路。

## 6. 相关文件

- `main.go`（含 `setupTelemetry`/`setupDB`/中间件）
- `deploy/charts/gin-demo/files/app-config.yaml`（应用配置：service / database / observability）
- `deploy/charts/gin-demo/values.yaml`（部署参数：镜像/副本/资源/Ingress、config 挂载、serviceMonitor、database Secret 名）
- `deploy/charts/gin-demo/templates/configmap.yaml`（files/app-config.yaml → ConfigMap）
- `deploy/charts/gin-demo/templates/deployment.yaml`（挂 ConfigMap + 注入 APP_CONFIG / DATABASE_DSN）
- `docs/argocd-deploy.md`（从零部署手册，第 3 节已同步双路说明）
- WSL 侧：`/root/k8s/forge/observability/prometheus/values.yaml`（enableOTLPReceiver）；`/dev-environment.md`（集群状态记录）
