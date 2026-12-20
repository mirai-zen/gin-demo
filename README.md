# gin-demo

Go + Gin 的最小 demo 服务，带 OpenTelemetry（OTLP/HTTP → Jaeger）链路追踪和 Prometheus 指标，用于演练「GitHub Actions 构建 → ArgoCD 部署到 forge k8s 集群」这条链路。

## 接口

| 路径 | 说明 |
| --- | --- |
| `GET /healthz` | 健康检查，返回 `{"status":"ok","service":"gin-demo","version":"dev"}` |
| `GET /hello/:name` | 示例业务接口，返回 `hello, <name>!` 和 trace_id |
| `POST /visits/:name?note=...` | 往 MySQL `visits` 表写一行（需要 `DATABASE_DSN`） |
| `GET /visits` | 读最近 20 条访问记录 |
| `GET /metrics` | Prometheus 指标（`gin_demo_http_requests_total`、`gin_demo_http_request_duration_seconds`），供 ServiceMonitor 拉取 |

## 可观测性

- **链路追踪**：Service 里起了 OTLP/HTTP exporter，读 `app-config.yaml` 的 `observability.otlpEndpoint`（env `OTEL_EXPORTER_OTLP_ENDPOINT` 可覆盖）。默认 `http://tempo.observability.svc:4318`（Tempo 2.9，替代原 Jaeger），在 Grafana 的 Tempo 数据源（Explore / Traces Drilldown）里按 `service.name=gin-demo` 查看 trace；`http://tempo.mirai-wsl.net` 亦可直接查 `/api/search`。
- **指标**：`/metrics` 暴露在 8080 端口；chart 带一个 `ServiceMonitor`（`monitoring.coreos.com/v1`），Prometheus 会自动发现并抓取（job 名 `gin-demo`），指标在 `http://prom.mirai-wsl.net` 查 `gin_demo_http_requests_total`。
- **日志**：统一写 **stdout 单行 JSON**（`log/slog` JSONHandler），由 **Grafana Alloy** DaemonSet 采集进 Loki；查询用 `{namespace="forge-dev", app="gin-demo"}`，字段可直接 `| json` 展开。每条请求日志含 `method`、`route`、`status`、`duration_ms`、`trace_id`、`span_id`（可跳 Tempo）。OTLP 直推 Loki 为可选项（`app-config.yaml` 的 `observability.logsEndpoint` 默认留空，避免与 stdout 重复）。日志级别由 `logging.level`（或 env `LOG_LEVEL`）控制，默认 `info`。
- **指标（双路）**：ServiceMonitor 拉 `/metrics`（`gin_demo_http_*`）；同时应用通过 OTLP 推到 Prometheus OTLP 接收器（`gin_demo_otlp_*`，需 `web.enable-otlp-receiver=true`）。
- **数据库**：MySQL 在 WSL Docker（`host.docker.internal:3306`，库 `gin_demo`，表 `visits`）；DSN 由 namespace 里的 Secret `gin-demo-db` 提供（`DATABASE_DSN`），不写在 values 里。`/healthz` 会返回 `db: ok`。
- 详细接入说明和验证命令：`docs/observability-db.md`。

## 目录

```
main.go                             # 服务代码（gin + otel + prometheus）
Dockerfile                          # 多阶段：golang:1.26-alpine → distroless static
deploy/
  charts/gin-demo/                  # Helm chart（Deployment / Service / Ingress / ServiceMonitor）
    Chart.yaml
    values.yaml                     # 部署参数；image.tag 由 CI 回写
    files/app-config.yaml           # 应用配置（非敏感）：服务标识、OTel endpoint、DB 开关
    templates/
      configmap.yaml                # 把 files/app-config.yaml 打成 ConfigMap 挂载
      deployment.yaml               # 挂载配置 + 注入 Secret(DSN)
      ingress.yaml / service.yaml / servicemonitor.yaml
  argocd/application.yaml           # ArgoCD Application（手工 apply 一次）
.github/workflows/ci-cd.yml         # CI：build + push GHCR + 回写 image.tag
```

## 本地跑

```bash
# 不设任何 OTEL_* / DATABASE_DSN：三种 signals noop、db disabled，服务照常起
go run .
curl localhost:8080/healthz
curl localhost:8080/hello/world

# 本地接集群可观测性（经 port-forward）：
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:14318 \
OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://127.0.0.1:13100/otlp/v1/logs \
OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=http://127.0.0.1:19091/api/v1/otlp/v1/metrics \
DATABASE_DSN='gin_demo:<pw>@tcp(127.0.0.1:3306)/gin_demo?parseTime=true' go run .
```
