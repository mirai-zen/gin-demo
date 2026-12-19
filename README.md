# gin-demo

Go + Gin 的最小 demo 服务，带 OpenTelemetry（OTLP/HTTP → Jaeger）链路追踪和 Prometheus 指标，用于演练「GitHub Actions 构建 → ArgoCD 部署到 forge k8s 集群」这条链路。

## 接口

| 路径 | 说明 |
| --- | --- |
| `GET /healthz` | 健康检查，返回 `{"status":"ok","service":"gin-demo","version":"dev"}` |
| `GET /hello/:name` | 示例业务接口，返回 `hello, <name>!` 和 trace_id |
| `GET /metrics` | Prometheus 指标（`gin_demo_http_requests_total`、`gin_demo_http_request_duration_seconds`） |

## 可观测性

- **链路追踪**：Service 里起了 OTLP/HTTP exporter，读环境变量 `OTEL_EXPORTER_OTLP_ENDPOINT`。chart 里默认注入 `http://jaeger.observability.svc:4318`，Jaeger v2 接收后可在 `http://jaeger.mirai-wsl.net` 的 Service 下拉里看到 `gin-demo`。
- **指标**：`/metrics` 暴露在 8080 端口；chart 带一个 `ServiceMonitor`（`monitoring.coreos.com/v1`），Prometheus 会自动发现并抓取（job 名 `gin-demo`），指标在 `http://prom.mirai-wsl.net` 查 `gin_demo_http_requests_total`。
- **日志**：Promtail 已经采集所有 Pod 的 stdout，Grafana 数据源选 Loki，按 `namespace="gin-demo"` 或 `app="gin-demo"` 过滤即可。

## 目录

```
main.go                             # 服务代码（gin + otel + prometheus）
Dockerfile                          # 多阶段：golang:1.26-alpine → distroless static
deploy/charts/gin-demo/             # Helm chart（Deployment / Service / Ingress / ServiceMonitor）
  Chart.yaml
  values.yaml                       # image.tag 由 CI 回写
  templates/*
argocd/application.yaml             # ArgoCD Application（手工 apply 一次）
.github/workflows/ci-cd.yml         # CI：build + push GHCR + 回写 image.tag
```

## 本地跑

```bash
go run .            # 监听 :8080，不带 OTLP endpoint 时 tracing 自动 noop
curl localhost:8080/healthz
curl localhost:8080/hello/world
```
